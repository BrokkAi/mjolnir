use super::super::tests::{BundleCall, PurgeCall, capture_viewer_call};
use super::*;
use mj_core::state::{SessionResourceAllocation, TurnOutcomeKind};
use std::collections::{BTreeMap, BTreeSet};
use std::sync::Mutex;

use axum::body::Body;
use axum::http::Request;
use axum::http::header::{CONTENT_TYPE, COOKIE, SET_COOKIE};
use http_body_util::BodyExt as _;
use mj_client::session::{
    ManagedSessionView, PendingRelaySubmit, PendingRelaySync, SessionHandleBackend,
};
use tokio::sync::{mpsc, watch};
use tower::ServiceExt as _;

use super::super::{
    ControllerRequest, ServerOptions, ServerRequests, ViewerOperation, ViewerOperationKind,
    ViewerProfile, ViewerSnapshot, router, tests::sample_config_state,
};

const MAILBOX_EVENT_RETRY_CHILD: &str = "MJ_API_MAILBOX_EVENT_RETRY_CHILD";

// Hard-won: suspend checkpoint errors reached the terminal as 500 without a daemon log entry.
#[tokio::test]
async fn terminal_suspend_internal_failure_is_logged_with_request_context() {
    #[derive(Clone)]
    struct LogWriter(Arc<Mutex<Vec<u8>>>);
    impl std::io::Write for LogWriter {
        fn write(&mut self, bytes: &[u8]) -> std::io::Result<usize> {
            self.0.lock().unwrap().extend_from_slice(bytes);
            Ok(bytes.len())
        }
        fn flush(&mut self) -> std::io::Result<()> {
            Ok(())
        }
    }
    let log = Arc::new(Mutex::new(Vec::new()));
    let output = log.clone();
    let subscriber = tracing_subscriber::fmt()
        .without_time()
        .with_ansi(false)
        .with_writer(move || LogWriter(output.clone()))
        .finish();
    if !mj_targets::test_isolation::global_log_in_isolated_child(
        module_path!(),
        "terminal_suspend_internal_failure_is_logged_with_request_context",
        subscriber,
    ) {
        return;
    }

    let backend = Arc::new(FakeBackend {
        profile_backend: true,
        ..Default::default()
    });
    let (mut options, _actions, _snapshots, _bundles, _client_state) =
        api_options_with_client_state(backend, |_| {}, absent_preferences_path(), None);
    options.set_loopback_token("terminal-token".into());
    let app = router(options);
    let refused = app
        .clone()
        .oneshot(
            Request::post("/api/v1/sessions/lifecycle/start")
                .header(AUTHORIZATION, "Bearer terminal-token")
                .header(CONTENT_TYPE, "application/json")
                .body(Body::from(
                    r#"{"operation":"suspend","options":{"session_id":"refused"}}"#,
                ))
                .unwrap(),
        )
        .await
        .unwrap();
    assert_eq!(refused.status(), StatusCode::CONFLICT);
    assert!(log.lock().unwrap().is_empty());
    let response = app
        .clone()
        .oneshot(
            Request::post("/api/v1/sessions/lifecycle/start")
                .header(AUTHORIZATION, "Bearer terminal-token")
                .header(CONTENT_TYPE, "application/json")
                .body(Body::from(
                    r#"{"operation":"suspend","options":{"session_id":"session-1"}}"#,
                ))
                .unwrap(),
        )
        .await
        .unwrap();
    assert_eq!(response.status(), StatusCode::INTERNAL_SERVER_ERROR);
    assert_eq!(
        json_body(response).await["error"],
        "list structural Git state: not a directory"
    );
    let wait = app
        .clone()
        .oneshot(
            Request::post("/api/v1/sessions/lifecycle/wait")
                .header(AUTHORIZATION, "Bearer terminal-token")
                .header(CONTENT_TYPE, "application/json")
                .body(Body::from(
                    r#"{"session_id":"session-2","operation_id":"operation-1"}"#,
                ))
                .unwrap(),
        )
        .await
        .unwrap();
    assert_eq!(wait.status(), StatusCode::INTERNAL_SERVER_ERROR);
    let sync = app
        .oneshot(
            Request::post("/api/v1/sessions/session-3/sync")
                .header(AUTHORIZATION, "Bearer terminal-token")
                .body(Body::empty())
                .unwrap(),
        )
        .await
        .unwrap();
    assert_eq!(sync.status(), StatusCode::INTERNAL_SERVER_ERROR);
    let log = String::from_utf8(log.lock().unwrap().clone()).unwrap();
    assert_eq!(log.matches("HTTP API internal error").count(), 3, "{log}");
    for expected in [
        "WARN",
        "POST",
        "/api/v1/sessions/lifecycle/start",
        "session_id=\"session-1\"",
        "500",
        "list structural Git state: not a directory",
    ] {
        assert!(log.contains(expected), "missing {expected}: {log}");
    }
    let wait_line = log
        .lines()
        .find(|line| line.contains("/api/v1/sessions/lifecycle/wait"))
        .unwrap();
    assert!(
        wait_line.contains("session_id=\"session-2\""),
        "{wait_line}"
    );
    let sync_line = log
        .lines()
        .find(|line| line.contains("sync fixture failed"))
        .unwrap();
    assert!(
        sync_line.contains("/api/v1/sessions/session-3/sync"),
        "{sync_line}"
    );
}

#[tokio::test]
async fn import_acknowledgement_keeps_admission_with_its_response_bytes() {
    let gate = Arc::new(mj_store::upgrade::Gate::default());
    let admission = gate.enter_unless_draining("import registration").unwrap();
    let response = terminal_operations::import_acknowledgement(admission);
    assert_eq!(response.status(), StatusCode::OK);
    assert!(!gate.try_close());

    let mut body = response.into_body();
    let bytes = body.frame().await.unwrap().unwrap().into_data().unwrap();
    assert!(body.frame().await.is_none());
    drop(body);
    assert_eq!(&bytes[..], b"{}");
    assert!(!gate.try_close());

    drop(bytes);
    assert!(gate.try_close());
}

// Hard-won: c6ac3b7aa: new sync requests extended an already draining handoff.
#[tokio::test]
async fn wiki_sync_request_is_refused_during_handoff_drain() {
    let backend = Arc::new(FakeBackend::default());
    let (app, _actions, _snapshots, _bundles) = api_app(backend.clone(), |_| {});
    backend.upgrade_gate.begin_draining();
    let response = app
        .oneshot(
            bearer(Request::post("/api/v1/wiki/sync"))
                .body(Body::empty())
                .unwrap(),
        )
        .await
        .unwrap();
    assert_eq!(response.status(), StatusCode::SERVICE_UNAVAILABLE);
    assert_eq!(
        response
            .headers()
            .get(crate::server::UPGRADE_HEADER)
            .unwrap(),
        "pending"
    );
    assert_eq!(json_body(response).await["code"], DAEMON_HANDOFF_CODE);
}

// Hard-won: 18753da4d: backend corruption was retried forever as a shutdown503.
#[tokio::test]
async fn wiki_backend_failures_are_not_retryable_shutdowns() {
    let (app, _actions, _snapshots, _bundles) = api_app(Arc::new(FakeBackend::default()), |_| {});
    for (method, path, expected) in [
        (
            "GET",
            "/api/v1/wiki/search?q=needle",
            "session history search failed: session history search is unavailable",
        ),
        (
            "POST",
            "/api/v1/wiki/sync",
            "session history sync failed: session history sync is unavailable",
        ),
        (
            "GET",
            "/api/v1/wiki/sync/watch?epoch=fixture&after=0",
            "session history sync watch failed: session history sync is unavailable",
        ),
    ] {
        let response = app
            .clone()
            .oneshot(
                bearer(Request::builder().method(method).uri(path))
                    .body(Body::empty())
                    .unwrap(),
            )
            .await
            .unwrap();
        assert_eq!(
            response.status(),
            StatusCode::INTERNAL_SERVER_ERROR,
            "{path}"
        );
        assert!(
            response
                .headers()
                .get(crate::server::UPGRADE_HEADER)
                .is_none()
        );
        assert_eq!(
            json_body(response).await,
            serde_json::json!({"error": expected})
        );
    }
}

// Hard-won: 3c523cbdd: CLI callers could not retrieve cleanup warnings after Destroy removed the record.
#[tokio::test]
async fn cleanup_notices_are_authenticated_and_readable_after_session_removal() {
    let (app, _actions, _snapshots, _bundles) =
        api_app(Arc::new(FakeBackend::default()), |snapshot| {
            snapshot.sessions = Default::default();
            snapshot.notices = vec![
                mj_client::daemon::RuntimeNotice {
                    id: 1,
                    session_id: "removed".into(),
                    text: "Cleanup failed; resources may remain.".into(),
                },
                mj_client::daemon::RuntimeNotice {
                    id: 2,
                    session_id: "other".into(),
                    text: "Another session's notice".into(),
                },
            ];
        });
    let path = "/api/v1/sessions/removed/notices";
    let denied = app
        .clone()
        .oneshot(Request::get(path).body(Body::empty()).unwrap())
        .await
        .unwrap();
    assert_eq!(denied.status(), StatusCode::UNAUTHORIZED);
    let response = app
        .oneshot(bearer(Request::get(path)).body(Body::empty()).unwrap())
        .await
        .unwrap();
    assert_eq!(response.status(), StatusCode::OK);
    let notices: Vec<mj_client::daemon::RuntimeNotice> =
        serde_json::from_slice(&response.into_body().collect().await.unwrap().to_bytes()).unwrap();
    assert_eq!(notices.len(), 1);
    assert_eq!(notices[0].session_id, "removed");
    assert_eq!(notices[0].text, "Cleanup failed; resources may remain.");
}

// The API, CLI, and doctor must agree on the profile failure without fetching
// the complete runtime projection or inspecting credential files themselves.
#[tokio::test]
async fn refused_profile_login_errors_are_authenticated_and_projected_into_sessions() {
    let failure = mj_client::quota::refused_login_message("claude");
    let (app, _actions, _snapshots, _bundles) = api_app(
        Arc::new(FakeBackend {
            login_errors: [("claude".into(), failure.clone())].into(),
            ..Default::default()
        }),
        |snapshot| {
            let ids = snapshot.sessions.0.keys().cloned().collect::<Vec<_>>();
            for id in ids {
                snapshot.sessions.0.get_mut(&id).unwrap().profile_id = "claude".into();
            }
        },
    );
    let path = "/api/v1/profiles/login-errors";
    let denied = app
        .clone()
        .oneshot(Request::get(path).body(Body::empty()).unwrap())
        .await
        .unwrap();
    assert_eq!(denied.status(), StatusCode::UNAUTHORIZED);
    for path in [path, "/api/v1/sessions", "/api/v1/sessions/session-1"] {
        let response = app
            .clone()
            .oneshot(bearer(Request::get(path)).body(Body::empty()).unwrap())
            .await
            .unwrap();
        assert_eq!(response.status(), StatusCode::OK, "{path}");
        let value: serde_json::Value =
            serde_json::from_slice(&response.into_body().collect().await.unwrap().to_bytes())
                .unwrap();
        if path.ends_with("login-errors") {
            assert_eq!(value["claude"], failure);
        } else if let Some(sessions) = value["sessions"].as_array() {
            assert!(!sessions.is_empty());
            assert!(
                sessions
                    .iter()
                    .all(|session| session["profile_login_error"] == failure)
            );
        } else {
            assert_eq!(value["profile_login_error"], failure);
        }
    }
}

// A disabled profile is not in the served list, but `with_disabled` still
// discovers it: the read answers what the harness advertises.
#[tokio::test]
async fn profile_config_with_disabled_discovers_profiles_the_snapshot_omits() {
    let (app, _actions, _snapshots, _bundles) = api_app(Arc::new(FakeBackend::default()), |_| {});
    let path = "/api/v1/profiles/retired/config";
    let refused = app
        .clone()
        .oneshot(bearer(Request::get(path)).body(Body::empty()).unwrap())
        .await
        .unwrap();
    assert_eq!(refused.status(), StatusCode::BAD_REQUEST);
    let answered = app
        .oneshot(
            bearer(Request::get(format!("{path}?with_disabled=true")))
                .body(Body::empty())
                .unwrap(),
        )
        .await
        .unwrap();
    assert_eq!(answered.status(), StatusCode::OK);
    let value: serde_json::Value =
        serde_json::from_slice(&answered.into_body().collect().await.unwrap().to_bytes()).unwrap();
    assert_eq!(value["model"], "kimi-code/k3");
}

// A discovery failure the person can fix keeps its refusal status and reason;
// any other discovery failure is the harness being unavailable.
// Hard-won: #1801: every discovery failure, refusals included, was answered 503.
#[tokio::test]
async fn profile_discovery_refusals_keep_their_status_and_other_failures_are_unavailable() {
    let refusal: fn() -> anyhow::Error = || {
        mj_core::refusal::Refusal::precondition(
            "profile \"dsh\": DSH profile patch /home/a/cordis.patch.yml is not valid YAML at line 2, column 8",
        )
        .into()
    };
    let internal: fn() -> anyhow::Error =
        || anyhow::anyhow!("ACP bridge exited with exit status: 3");
    for (failure, status, expected) in [
        (refusal, StatusCode::CONFLICT, "is not valid YAML at line 2"),
        (
            internal,
            StatusCode::SERVICE_UNAVAILABLE,
            "profile discovery failed: ACP bridge exited",
        ),
    ] {
        let backend = Arc::new(FakeBackend {
            profile_discovery_failure: Some(failure),
            ..FakeBackend::default()
        });
        let (app, mut actions, _, _) = api_app(backend, |_| {});
        let config = app
            .clone()
            .oneshot(
                bearer(Request::get(
                    "/api/v1/profiles/codex-1/config?with_disabled=true",
                ))
                .body(Body::empty())
                .unwrap(),
            )
            .await
            .unwrap();
        assert_eq!(config.status(), status);
        let body = json_body(config).await["error"]
            .as_str()
            .unwrap()
            .to_owned();
        assert!(body.contains(expected), "{body}");
        assert_eq!(
            body.matches("profile discovery failed").count(),
            usize::from(status == StatusCode::SERVICE_UNAVAILABLE),
            "{body}"
        );

        let start = app
            .oneshot(start_request(start_body(
                r#","model":"luna","effort":"high""#,
            )))
            .await
            .unwrap();
        assert_eq!(start.status(), status);
        let body = json_body(start).await["error"].as_str().unwrap().to_owned();
        assert!(body.contains(expected), "{body}");
        assert!(actions.try_recv().is_err(), "nothing was launched");
    }
}

#[tokio::test]
async fn guardian_stats_http_contract() {
    let (app, _, _, _) = api_app(Arc::new(FakeBackend::default()), |_| {});
    let denied = app
        .clone()
        .oneshot(
            Request::get("/api/v1/guardian/stats")
                .body(Body::empty())
                .unwrap(),
        )
        .await
        .unwrap();
    assert_eq!(denied.status(), StatusCode::UNAUTHORIZED);
    let response = app
        .oneshot(
            bearer(Request::get("/api/v1/guardian/stats"))
                .body(Body::empty())
                .unwrap(),
        )
        .await
        .unwrap();
    assert_eq!(response.status(), StatusCode::OK);
    let body = response.into_body().collect().await.unwrap().to_bytes();
    let stats: mj_core::guardian::GuardianStatsResponse = serde_json::from_slice(&body).unwrap();
    assert_eq!(stats, Default::default());
}

// HTTP contract integration: optional All and encoded profile names must reach
// the same store query, with authentication and no caching on the report.
#[tokio::test]
async fn usage_report_http_contract_preserves_filters_and_requires_authentication() {
    let expected = mj_core::usage::SessionUsageReport {
        agent_usage: vec![mj_core::usage::AgentUsageEstimate {
            role: mj_core::usage::UsageAgentRole::Primary,
            models: vec![mj_core::usage::ModelUsageEstimate {
                model: Some("gpt-6.1-terra".into()),
                unreported_turns: 2,
                cost_usd_ticks: Ok(10_000_000_000),
                ..Default::default()
            }],
            cost_usd_ticks: Ok(10_000_000_000),
        }],
        profile_usage: vec![mj_core::usage::ProfileUsageEstimate {
            profile: Some("codex".into()),
            cost_usd_ticks: Ok(10_000_000_000),
            ..Default::default()
        }],
        quota_usage: vec![mj_core::usage::ProfileQuotaUsage {
            profile: "codex".into(),
            consumed_basis_points: Some(125),
            covered_seconds: Some(3600),
            partial: true,
            monthly_price_usd: Some(200),
        }],
        cost_usd_ticks: Ok(10_000_000_000),
        ..Default::default()
    };
    let backend = Arc::new(FakeBackend {
        usage_result: expected.clone(),
        ..Default::default()
    });
    let (app, _actions, _snapshots, _bundles) = api_app(backend.clone(), |_| {});
    let denied = app
        .clone()
        .oneshot(
            Request::get("/api/v1/usage/report")
                .body(Body::empty())
                .unwrap(),
        )
        .await
        .unwrap();
    assert_eq!(denied.status(), StatusCode::UNAUTHORIZED);
    for path in [
        "/api/v1/usage/report",
        "/api/v1/usage/report?provider=OpenAI&profile=account%2Bapi&hour_start_ms=7200000&include_suspended=true",
        "/api/v1/usage/report?hour_start_ms=1&hour_starts_ms=7200001%2C0%2C7200001",
        "/api/v1/usage/report?hour_start_ms=7200000&hour_starts_ms=",
        // A client from before the hour graph still sends a period.
        "/api/v1/usage/report?period=daily",
    ] {
        let response = app
            .clone()
            .oneshot(bearer(Request::get(path)).body(Body::empty()).unwrap())
            .await
            .unwrap();
        assert_eq!(response.status(), StatusCode::OK);
        assert_eq!(response.headers()[API_VERSION_HEADER], API_VERSION);
        assert_eq!(response.headers()["cache-control"], "no-store");
        let bytes = response.into_body().collect().await.unwrap().to_bytes();
        let report: mj_core::usage::SessionUsageReport = serde_json::from_slice(&bytes).unwrap();
        assert_eq!(report, expected);
        // Responses from older daemons lack the additive role summary and the
        // additive unreported count on each model estimate.
        let mut legacy = serde_json::from_slice::<serde_json::Value>(&bytes).unwrap();
        let mut legacy_model = legacy["agent_usage"][0]["models"][0].clone();
        legacy_model
            .as_object_mut()
            .unwrap()
            .remove("unreported_turns");
        let legacy_model: mj_core::usage::ModelUsageEstimate =
            serde_json::from_value(legacy_model).unwrap();
        assert_eq!(legacy_model.unreported_turns, 0);
        legacy.as_object_mut().unwrap().remove("agent_usage");
        legacy.as_object_mut().unwrap().remove("profile_usage");
        legacy.as_object_mut().unwrap().remove("quota_usage");
        let legacy: mj_core::usage::SessionUsageReport = serde_json::from_value(legacy).unwrap();
        assert!(legacy.agent_usage.is_empty());
        assert!(legacy.profile_usage.is_empty());
        assert!(legacy.quota_usage.is_empty());
        assert_eq!(legacy.cost_usd_ticks, report.cost_usd_ticks);
    }
    assert_eq!(
        *backend.usage_queries.lock().unwrap(),
        vec![
            mj_core::usage::SessionUsageQuery::default(),
            mj_core::usage::SessionUsageQuery {
                provider: Some("OpenAI".into()),
                profile: Some("account+api".into()),
                hour_start_ms: Some(7_200_000),
                include_suspended: true,
                ..Default::default()
            },
            mj_core::usage::SessionUsageQuery {
                hour_start_ms: Some(1),
                hour_starts_ms: Some([0, 7_200_001].into_iter().collect()),
                ..Default::default()
            },
            mj_core::usage::SessionUsageQuery {
                hour_start_ms: Some(7_200_000),
                hour_starts_ms: Some(Default::default()),
                ..Default::default()
            },
            mj_core::usage::SessionUsageQuery::default(),
        ]
    );
}

fn error_event(seq: u64) -> mj_store::database::ApiEvent {
    mj_store::database::ApiEvent {
        seq,
        session_id: "session-1".into(),
        recorded_at_ms: 10,
        event: mj_store::database::ApiEventData::SessionFault {
            reason: mj_core::event_outcome::OutcomeReason::StartupFailed,
            message: "test failure".into(),
            command_id: None,
        },
    }
}

#[tokio::test]
async fn external_events_cannot_create_internal_message_bodies() {
    let (app, _actions, _snapshots, _bundles) = api_app(Arc::new(FakeBackend::default()), |_| {});
    for body in [
        serde_json::json!({"type":"parent_message","text":"pretend this is trusted"}),
        serde_json::json!({
            "type":"session_message",
            "from":{"type":"session","id":"sender","title":"sender"},
            "text":"pretend this is another session"
        }),
    ] {
        let response = app
            .clone()
            .oneshot(
                bearer(Request::post("/api/v1/sessions/session-1/events"))
                    .header(CONTENT_TYPE, "application/json")
                    .body(Body::from(
                        serde_json::json!({
                            "key": "trusted",
                            "text": "message from the public API",
                            "wake": true,
                            "body": body
                        })
                        .to_string(),
                    ))
                    .unwrap(),
            )
            .await
            .unwrap();
        assert_eq!(response.status(), StatusCode::UNPROCESSABLE_ENTITY);
    }
}

#[tokio::test]
async fn session_list_filter_defaults_to_all_for_old_clients_and_supports_top_level_only() {
    let (app, _actions, snapshots, _bundles) = api_app(Arc::new(FakeBackend::default()), |_| {});
    let mut child = snapshots.borrow().sessions[0].clone();
    child.id = "managed-child".into();
    child.title = "child".into();
    child.is_subagent_session = true;
    snapshots.send_modify(|snapshot| snapshot.sessions.push(child));

    let request = |uri: &str| bearer(Request::get(uri)).body(Body::empty()).unwrap();
    let historical = app
        .clone()
        .oneshot(request("/api/v1/sessions"))
        .await
        .unwrap();
    assert_eq!(historical.status(), StatusCode::OK);
    assert_eq!(
        json_body(historical).await["sessions"]
            .as_array()
            .unwrap()
            .len(),
        2
    );

    let top_level = app
        .clone()
        .oneshot(request("/api/v1/sessions?all=false"))
        .await
        .unwrap();
    let listed = json_body(top_level).await;
    let sessions = listed["sessions"].as_array().unwrap();
    assert_eq!(sessions.len(), 1);
    assert_ne!(sessions[0]["id"], "managed-child");

    let all = app
        .oneshot(request("/api/v1/sessions?all=true"))
        .await
        .unwrap();
    assert_eq!(
        json_body(all).await["sessions"].as_array().unwrap().len(),
        2
    );
}

#[tokio::test]
async fn authenticated_message_route_passes_sender_and_target_to_daemon_operation() {
    let backend = Arc::new(FakeBackend::default());
    let (app, _actions, _snapshots, _bundles) = api_app(backend.clone(), |_| {});
    let response = app
        .oneshot(
            bearer(Request::post("/api/v1/sessions/recipient/message"))
                .header(CONTENT_TYPE, "application/json")
                .body(Body::from(
                    serde_json::json!({
                        "request_id":"request-1",
                        "sender_session_id":"sender-1",
                        "text":"check the final patch"
                    })
                    .to_string(),
                ))
                .unwrap(),
        )
        .await
        .unwrap();
    assert_eq!(response.status(), StatusCode::ACCEPTED);
    let result = json_body(response).await;
    assert_eq!(result["session_id"], "recipient");
    assert_eq!(result["via"], "mailbox");
    let requests = backend.message_requests.lock().unwrap();
    assert_eq!(requests.len(), 1);
    assert_eq!(requests[0].sender_session_id, "sender-1");
    assert_eq!(requests[0].target_session_id, "recipient");
    assert_eq!(requests[0].text, "check the final patch");
    assert_eq!(requests[0].request_id, "request-1");
    assert!(requests[0].created_at_ms > 0);
}

/// The body limit stands in front of the prompt validator, so it must admit
/// every prompt the worker's relay can take, however a client escapes it, and
/// a body it refuses must say how much would have fit. `mj message` reaches
/// this route.
// Hard-won: #1556: a prompt the worker could take was refused as an unexplained 413
#[tokio::test]
async fn every_prompt_the_relay_takes_reaches_the_validator_and_refusals_name_their_limits() {
    use super::super::{MAX_BODY_BYTES, MAX_PROMPT_TEXT_BODY_BYTES};
    use mj_core::relay::RELAY_COMMAND_BYTE_BUDGET;
    let backend = Arc::new(FakeBackend {
        live_view: Some(live_view("flash", &["high"])),
        ..FakeBackend::default()
    });
    let (app, _actions, _snapshots, _bundles) = api_app(backend.clone(), |snapshot| {
        snapshot.sessions[0].capabilities.prompt = true;
    });
    let send = |body: String| {
        bearer(Request::post("/api/v1/sessions/session-1/message"))
            .header(CONTENT_TYPE, "application/json")
            .body(Body::from(body))
            .unwrap()
    };
    let json = |request_id: &str, text: &str| {
        serde_json::json!({"request_id": request_id, "text": text}).to_string()
    };
    // What a prompt of `count` copies of `unit` costs as the worker's command.
    let command_bytes = |unit: &str, count: usize| {
        let command = mj_core::relay::RelayCommand::Prompt {
            prompt: vec![agent_client_protocol::v1::schema::ContentBlock::Text(
                agent_client_protocol::v1::schema::TextContent::new(unit.repeat(count)),
            )],
        };
        serde_json::to_vec(&command).unwrap().len()
    };
    let largest = |unit: &str| {
        let envelope = command_bytes(unit, 0);
        let each = command_bytes(unit, 1) - envelope;
        (RELAY_COMMAND_BYTE_BUDGET - envelope) / each
    };

    // A control character costs six bytes in both encodings; an emoji costs
    // four as serde_json writes it and twelve from a client that escapes all
    // non-ASCII, as Python's json module does by default; an ASCII letter
    // costs one, or six from a client that escapes it.
    let control = largest("\u{1}");
    let body = json("control", &"\u{1}".repeat(control));
    assert!(body.len() > MAX_BODY_BYTES);
    let response = app.clone().oneshot(send(body)).await.unwrap();
    let status = response.status();
    assert_eq!(
        status,
        StatusCode::ACCEPTED,
        "{}",
        json_body(response).await
    );
    let emoji = largest("\u{1F600}");
    let body = format!(
        r#"{{"request_id":"escaped","text":"{}"}}"#,
        "\\ud83d\\ude00".repeat(emoji)
    );
    assert!(body.len() > 3 * RELAY_COMMAND_BYTE_BUDGET - 1024);
    let response = app.clone().oneshot(send(body)).await.unwrap();
    let status = response.status();
    assert_eq!(
        status,
        StatusCode::ACCEPTED,
        "{}",
        json_body(response).await
    );
    let letters = largest("a");
    let body = format!(
        r#"{{"request_id":"letters","text":"{}"}}"#,
        "\\u0061".repeat(letters)
    );
    assert!(body.len() > 6 * RELAY_COMMAND_BYTE_BUDGET - 1024);
    let response = app.clone().oneshot(send(body)).await.unwrap();
    let status = response.status();
    assert_eq!(
        status,
        StatusCode::ACCEPTED,
        "{}",
        json_body(response).await
    );
    assert_eq!(backend.submissions.lock().unwrap().len(), 3);

    let response = app
        .clone()
        .oneshot(send(json("one-more", &"\u{1}".repeat(control + 1))))
        .await
        .unwrap();
    assert_eq!(response.status(), StatusCode::BAD_REQUEST);
    let refusal = json_body(response).await["error"].to_string();
    assert!(
        refusal.contains(&format!("maximum {RELAY_COMMAND_BYTE_BUDGET}")),
        "{refusal}"
    );

    let response = app
        .clone()
        .oneshot(send(json(
            "too-large",
            &"x".repeat(MAX_PROMPT_TEXT_BODY_BYTES),
        )))
        .await
        .unwrap();
    assert_eq!(response.status(), StatusCode::PAYLOAD_TOO_LARGE);
    let refusal = json_body(response).await["error"].to_string();
    assert!(
        refusal.contains(&format!("({MAX_PROMPT_TEXT_BODY_BYTES} bytes)")),
        "{refusal}"
    );

    // A route without a limit of its own refuses under the general one, and
    // keeps the header a client checks before it reads the refusal.
    let response = app
        .clone()
        .oneshot(
            bearer(Request::patch("/api/v1/sessions/session-1/config"))
                .header(CONTENT_TYPE, "application/json")
                .body(Body::from(vec![b' '; MAX_BODY_BYTES + 1]))
                .unwrap(),
        )
        .await
        .unwrap();
    assert_eq!(response.status(), StatusCode::PAYLOAD_TOO_LARGE);
    assert!(response.headers().contains_key(super::API_VERSION_HEADER));
    let refusal = json_body(response).await["error"].to_string();
    assert!(
        refusal.contains(&format!("({MAX_BODY_BYTES} bytes)")),
        "{refusal}"
    );

    let response = app
        .oneshot(send(json(&"c".repeat(65), "short")))
        .await
        .unwrap();
    assert_eq!(response.status(), StatusCode::BAD_REQUEST);
    let refusal = json_body(response).await["error"].to_string();
    assert!(refusal.contains("use 1-64 ASCII letters"), "{refusal}");
    assert_eq!(backend.submissions.lock().unwrap().len(), 3);
}

/// A message with no sender comes from the user's own shell, so it is the
/// user's prompt and takes the prompt endpoint's path: it waits for a session
/// still starting, and its request id is the command id, so a retry after an
/// ambiguous reply names the same command and the worker answers the same
/// turn.
#[tokio::test]
async fn a_message_without_a_sender_is_submitted_as_the_users_prompt() {
    let backend = Arc::new(FakeBackend {
        live_view: Some(live_view("flash", &["high"])),
        ..FakeBackend::default()
    });
    let (app, _actions, snapshot_tx, _bundles) = api_app(backend.clone(), waiting_for_its_worker);
    let send = || {
        bearer(Request::post("/api/v1/sessions/session-1/message"))
            .header(CONTENT_TYPE, "application/json")
            .body(Body::from(
                r#"{"request_id":"user-message-1","text":"check the final patch"}"#,
            ))
            .unwrap()
    };
    let held = mj_core::runtime::spawn(app.clone().oneshot(send()));
    tokio::time::sleep(std::time::Duration::from_millis(50)).await;
    assert!(
        !held.is_finished() && backend.submissions.lock().unwrap().is_empty(),
        "a message to a session that is still starting waits for it, as a prompt does"
    );

    snapshot_tx.send_modify(|snapshot| snapshot.sessions[0].capabilities.prompt = true);
    let first = held.await.unwrap().unwrap();
    assert_eq!(first.status(), StatusCode::ACCEPTED);
    let first = json_body(first).await;
    assert_eq!(
        first,
        serde_json::json!({"session_id":"session-1","via":"turn","turn_id":1})
    );
    let again = app.oneshot(send()).await.unwrap();
    assert_eq!(again.status(), StatusCode::ACCEPTED);
    assert_eq!(json_body(again).await, first);

    let plain_prompt = mj_core::relay::RelayCommand::Prompt {
        prompt: vec![agent_client_protocol::v1::schema::ContentBlock::Text(
            agent_client_protocol::v1::schema::TextContent::new("check the final patch"),
        )],
    };
    assert_eq!(
        *backend.submissions.lock().unwrap(),
        vec![
            ("user-message-1".to_owned(), plain_prompt.clone()),
            ("user-message-1".to_owned(), plain_prompt),
        ],
        "both attempts are the same plain prompt under the request id"
    );
    assert!(
        backend.message_requests.lock().unwrap().is_empty(),
        "nothing went to the mailbox route"
    );
}

#[tokio::test]
async fn external_event_same_key_retries_ignore_creation_time() {
    if std::env::var_os(MAILBOX_EVENT_RETRY_CHILD).is_none() {
        let root = tempfile::tempdir().unwrap();
        mj_targets::test_isolation::IsolatedTest::new(mj_targets::test_isolation::test_name(
            module_path!(),
            "external_event_same_key_retries_ignore_creation_time",
        ))
        .env(MAILBOX_EVENT_RETRY_CHILD, "1")
        .isolated_store(root.path())
        .run();
        return;
    }

    let writer = mj_store::database::install_isolated_test_writer();
    let mut target = mj_store::database::test_session("session-1", "project");
    target.no_github_events = true;
    mj_store::database::save_session(&target).unwrap();
    mj_store::database::save_session(&mj_store::database::test_session("session-2", "project"))
        .unwrap();
    let (app, _actions, _snapshots, _bundles) = api_app(Arc::new(FakeBackend::default()), |_| {});
    let request = |text: &str, wake: bool| {
        bearer(Request::post("/api/v1/sessions/session-1/events"))
            .header(CONTENT_TYPE, "application/json")
            .body(Body::from(
                serde_json::json!({"key":"retry","text":text,"wake":wake}).to_string(),
            ))
            .unwrap()
    };

    let first = app
        .clone()
        .oneshot(request("same event", false))
        .await
        .unwrap();
    assert_eq!(first.status(), StatusCode::ACCEPTED);
    assert!(json_body(first).await["inserted"].as_bool().unwrap());
    let event_key = "api:session-1:retry";
    let first_row = mj_store::database::pending_mailbox_events(10)
        .unwrap()
        .into_iter()
        .find(|row| row.event_key == event_key)
        .unwrap();
    let original_created_at = serde_json::from_str::<serde_json::Value>(&first_row.event_json)
        .unwrap()["created_at_ms"]
        .as_u64()
        .unwrap();

    tokio::time::sleep(std::time::Duration::from_millis(10)).await;
    let retry = app
        .clone()
        .oneshot(request("same event", false))
        .await
        .unwrap();
    assert_eq!(retry.status(), StatusCode::ACCEPTED);
    assert!(!json_body(retry).await["inserted"].as_bool().unwrap());
    let rows = mj_store::database::pending_mailbox_events(10).unwrap();
    assert_eq!(rows.len(), 1);
    assert_eq!(
        serde_json::from_str::<serde_json::Value>(&rows[0].event_json).unwrap()["created_at_ms"],
        original_created_at
    );

    for request in [request("changed text", false), request("same event", true)] {
        let response = app.clone().oneshot(request).await.unwrap();
        assert_eq!(response.status(), StatusCode::CONFLICT);
    }
    let original = serde_json::from_str::<serde_json::Value>(&first_row.event_json).unwrap();
    assert!(
        mj_store::database::enqueue_mailbox_event(
            event_key,
            "session-2",
            &original.to_string(),
            false,
            false,
        )
        .is_err()
    );

    writer.shutdown().unwrap();
}

#[test]
fn legacy_event_json_remains_readable_in_outbox_rows() {
    const CHILD: &str = "MJ_API_LEGACY_MAILBOX_ROW_CHILD";
    if std::env::var_os(CHILD).is_none() {
        let root = tempfile::tempdir().unwrap();
        mj_targets::test_isolation::IsolatedTest::new(mj_targets::test_isolation::test_name(
            module_path!(),
            "legacy_event_json_remains_readable_in_outbox_rows",
        ))
        .env(CHILD, "1")
        .isolated_store(root.path())
        .run();
        return;
    }

    let writer = mj_store::database::install_isolated_test_writer();
    mj_store::database::save_session(&mj_store::database::test_session("session-1", "project"))
        .unwrap();
    let legacy = serde_json::json!({
        "key":"github:acme/repo#12:comment:3",
        "source":"github",
        "wake":true,
        "text":"A comment from an older daemon.",
        "created_at_ms":42
    });
    assert!(
        mj_store::database::enqueue_mailbox_event(
            "github:acme/repo#12:comment:3",
            "session-1",
            &legacy.to_string(),
            true,
            false,
        )
        .unwrap()
        .inserted()
    );
    let row = mj_store::database::pending_mailbox_events(10)
        .unwrap()
        .into_iter()
        .next()
        .unwrap();
    let event: mj_core::mailbox::MailboxEvent = serde_json::from_str(&row.event_json).unwrap();
    assert_eq!(
        event.body,
        mj_core::mailbox::MailboxEventBody::PlainText {
            text: "A comment from an older daemon.".into()
        }
    );
    assert!(
        !mj_store::database::enqueue_mailbox_event(
            &event.key,
            &row.target_session_id,
            &serde_json::to_string(&event).unwrap(),
            true,
            false,
        )
        .unwrap()
        .inserted()
    );
    writer.shutdown().unwrap();
}

#[tokio::test]
async fn bundle_export_distinguishes_deferral_from_failure() {
    for fails in [false, true] {
        let (app, _actions, _snapshots, _bundles) = api_app(
            Arc::new(FakeBackend {
                bundle_fails: fails,
                ..Default::default()
            }),
            |_| {},
        );
        let response = app
            .oneshot(
                bearer(Request::post("/api/v1/sessions/session-1/export"))
                    .header(CONTENT_TYPE, "application/json")
                    .body(Body::from(r#"{"kind":"bundle"}"#))
                    .unwrap(),
            )
            .await
            .unwrap();
        assert_eq!(
            response.status(),
            if fails {
                StatusCode::INTERNAL_SERVER_ERROR
            } else {
                StatusCode::CONFLICT
            }
        );
    }
}

#[tokio::test]
async fn github_token_route_returns_the_selected_installation_token() {
    let (app, _actions, _snapshots, _bundles) = api_app(
        Arc::new(FakeBackend {
            installation_token: Some("installation-secret".into()),
            ..Default::default()
        }),
        |_| {},
    );
    let response = app
        .oneshot(
            bearer(Request::get(
                "/api/v1/github-token?repo=acme%2Fproject&repo=acme%2Ftools",
            ))
            .body(Body::empty())
            .unwrap(),
        )
        .await
        .unwrap();
    let status = response.status();
    let api_version = response.headers()[API_VERSION_HEADER].clone();
    let cache_control = response.headers()["cache-control"].clone();
    let body = response.into_body().collect().await.unwrap().to_bytes();
    assert_eq!(status, StatusCode::OK, "{}", String::from_utf8_lossy(&body));
    assert_eq!(api_version, API_VERSION);
    assert_eq!(cache_control, "no-store");
    let token: GithubTokenResponse = serde_json::from_slice(&body).unwrap();
    assert_eq!(token.token, "installation-secret");
}

#[tokio::test]
async fn github_token_route_explains_when_the_app_is_not_configured() {
    let (app, _actions, _snapshots, _bundles) = api_app(Arc::new(FakeBackend::default()), |_| {});
    let response = app
        .oneshot(
            bearer(Request::get("/api/v1/github-token?owner=acme"))
                .body(Body::empty())
                .unwrap(),
        )
        .await
        .unwrap();
    assert_eq!(response.status(), StatusCode::SERVICE_UNAVAILABLE);
    let body = response.into_body().collect().await.unwrap().to_bytes();
    let error: serde_json::Value = serde_json::from_slice(&body).unwrap();
    assert!(error["error"].as_str().unwrap().contains("[github.app]"));
}

// Hard-won: b9a90454: dashboard-created sessions were published with their IDs as titles.
#[test]
fn a_session_nobody_has_named_is_published_by_its_creation_title_not_its_id() {
    // F-12: a dashboard-created session listed its hex id as its title.
    let (config, mut state) = sample_config_state();
    let record = state.sessions.get_mut("session-1").unwrap();
    record.session_title_override = None;
    record.acp_session_title = None;
    record.title = "proj via fake".into();
    let snapshot = ViewerSnapshot::from_config_state(&config, &state, 1);
    assert_eq!(snapshot.sessions[0].title, "proj via fake");

    state
        .sessions
        .get_mut("session-1")
        .unwrap()
        .acp_session_title = Some("Fix the parser".into());
    let snapshot = ViewerSnapshot::from_config_state(&config, &state, 1);
    assert_eq!(snapshot.sessions[0].title, "Fix the parser");
}

// Hard-won: b9a90454: prompt --wait reported running from a stale session view.
#[tokio::test]
async fn a_finished_wait_does_not_report_the_session_still_running() {
    // F-12: `prompt --wait --json` answered with `chat_phase: running` because
    // the published view had not caught up with the live actor yet.
    let (config, state) = sample_config_state();
    let snapshot = ViewerSnapshot::from_config_state(&config, &state, 1);
    let mut session = snapshot.sessions[0].clone();
    session.chat_phase = crate::server::ViewerChatPhase::Running;
    let observation = WaitObservation {
        execution: MaterializedExecutionState::Idle,
        ..WaitObservation::default()
    };
    let backend: Arc<dyn SubagentBackend> = Arc::new(FakeBackend::default());

    let response = finish_wait(
        &backend,
        "session-1",
        &session,
        observation,
        WaitDecision::simple(WaitOutcome::Finished, None),
        None,
    )
    .await
    .unwrap();

    assert_eq!(
        response.session.chat_phase,
        crate::server::ViewerChatPhase::Idle
    );
}

#[tokio::test]
async fn wait_uses_fresh_worker_idle_state_and_retains_other_subtree_work() {
    let (config, state) = sample_config_state();
    let snapshot = ViewerSnapshot::from_config_state(&config, &state, 1);
    let mut session = snapshot.sessions[0].clone();
    session.lifecycle = ViewerLifecycleCategory::Live;
    session.is_idle = false;
    session.verdict.idle = false;
    session.verdict.working = true;
    let backend: Arc<dyn SubagentBackend> = Arc::new(FakeBackend::default());

    for (working_descendants, review_working, review_status, subtree_idle) in [
        (0, false, None, true),
        (1, false, None, false),
        (0, true, Some("Reviewing"), false),
        (0, false, Some("Waiting for input"), true),
    ] {
        session.verdict.working_descendants = working_descendants;
        session.verdict.review_working = review_working;
        session.turn_review = review_status.map(|status| {
            Box::new(crate::server::ViewerTurnReview {
                child_session_id: None,
                status: status.into(),
                roles: Vec::new(),
                verdict: None,
            })
        });
        let response = finish_wait(
            &backend,
            "session-1",
            &session,
            WaitObservation {
                activity: mj_core::activity::ActivityState::Idle { since_ms: None },
                execution: MaterializedExecutionState::Idle,
                ..WaitObservation::default()
            },
            WaitDecision::simple(WaitOutcome::Finished, None),
            None,
        )
        .await
        .unwrap();

        assert!(response.session.is_idle);
        assert_eq!(response.session.subtree_idle, subtree_idle);
        assert_eq!(response.session.working_subagents, working_descendants);
    }
}

#[tokio::test(start_paused = true)]
async fn session_wait_settles_while_a_subagent_is_working() {
    let (app, _actions, _snapshot_tx, _bundles) =
        api_app(Arc::new(FakeBackend::default()), |snapshot| {
            let session = &mut snapshot.sessions[0];
            session.lifecycle = ViewerLifecycleCategory::Live;
            session.capabilities.prompt = true;
            session.is_idle = false;
            session.verdict.working = true;
            session.verdict.working_descendants = 1;
        });

    let response = spawn_wait(app, r#"{"timeout_secs":1}"#)
        .await
        .unwrap()
        .unwrap();
    assert_eq!(response.status(), StatusCode::OK);
    let body = json_body(response).await;
    assert_eq!(body["outcome"], "finished");
    assert_eq!(body["session"]["is_idle"], true);
    assert_eq!(body["session"]["subtree_idle"], false);
    assert_eq!(body["session"]["working_subagents"], 1);
}

#[tokio::test]
async fn wait_reports_background_knowledge_without_claiming_checkpoint_readiness() {
    let root = tempfile::tempdir().unwrap();
    let relay = mj_worker::relay::DurableRelay::open(root.path(), "session-1", "1.0.0").unwrap();
    let materialized = mj_core::state::MaterializedSession::empty("session-1");
    let mut live = mj_client::session::ManagedSessionView {
        attention: Default::default(),
        connected: true,
        connection_generation: 1,
        error: None,
        snapshot: Some(mj_core::state::ManagedSessionSnapshot {
            subagent_requests: Default::default(),
            subagent_completions: Default::default(),
            subagent_peer_accepted_requests: Default::default(),
            subagent_queue_error: None,
            window: mj_core::state::ProjectionWindow::of(&materialized),
            materialized,
            operational: relay.operational_state().into(),
            latest_credential_sync_signal: None,
            worker_build: None,
        }),
    };
    let (config, state) = sample_config_state();
    let snapshot = ViewerSnapshot::from_config_state(&config, &state, 1);
    // The runtime snapshot publishes this for an attached, idle session.
    let mut session = snapshot.sessions[0].clone();
    session.capabilities.prompt = true;
    let session = &session;
    let backend: Arc<dyn SubagentBackend> = Arc::new(FakeBackend::default());
    for known in [None, Some(false), Some(true)] {
        live.snapshot
            .as_mut()
            .unwrap()
            .operational
            .background_work_known = known;
        let observation = build_observation(&snapshot, session, Some(&live), None, None);
        let decision = resolve_wait(&observation, &WaitRequest::default()).unwrap();
        let response = finish_wait(&backend, &session.id, session, observation, decision, None)
            .await
            .unwrap();
        assert_eq!(response.session.background_work.unwrap().known, known);
    }
    live.snapshot
        .as_mut()
        .unwrap()
        .operational
        .background_commands
        .push(mj_core::relay::BackgroundCommand {
            id: "task-1".into(),
            started_at_ms: 1,
            command: "background agent".into(),
            can_stop: false,
        });
    let observation = build_observation(&snapshot, session, Some(&live), None, None);
    assert_eq!(observation.background_work.unwrap().tasks[0].id, "task-1");
    live.connected = false;
    assert!(
        build_observation(&snapshot, session, Some(&live), None, None)
            .background_work
            .is_none()
    );
}

#[tokio::test]
async fn event_stream_replays_then_follows_live_events_with_version_and_ids() {
    let backend = Arc::new(FakeBackend::default());
    backend
        .events
        .lock()
        .unwrap()
        .extend([error_event(1), error_event(2)]);
    let (app, _actions, snapshots, _bundles) = api_app(backend.clone(), |snapshot| {
        // A session outside the requested workspace must never appear in the
        // activity feed, even when it changes while this stream is connected.
        let mut other = snapshot.sessions[0].clone();
        other.id = "other-session".into();
        other.workspace_id = "other-workspace".into();
        snapshot.sessions.push(other);
    });
    let response = app
        .oneshot(
            bearer(Request::get(
                "/api/v1/events?session_id=session-1&workspace_id=default",
            ))
            .header("Last-Event-ID", "1")
            .body(Body::empty())
            .unwrap(),
        )
        .await
        .unwrap();
    assert_eq!(response.status(), StatusCode::OK);
    assert_eq!(response.headers()[API_VERSION_HEADER], API_VERSION);
    assert_eq!(response.headers()[CONTENT_TYPE], "text/event-stream");
    let mut body = response.into_body();
    let frame = tokio::time::timeout(Duration::from_secs(2), body.frame())
        .await
        .unwrap()
        .unwrap()
        .unwrap();
    let text = std::str::from_utf8(frame.data_ref().unwrap()).unwrap();
    assert!(text.contains("id: 2"), "{text}");
    assert!(text.contains("event: session_fault"), "{text}");
    let text = next_event_frame(&mut body).await;
    assert!(text.contains("event: activity_changed"), "{text}");
    assert!(!text.lines().any(|line| line.starts_with("id:")), "{text}");
    assert!(text.contains("\"seq\":2"), "{text}");
    assert!(text.contains("\"session_id\":\"session-1\""), "{text}");
    assert!(!text.contains("other-session"), "{text}");
    backend.events.lock().unwrap().push(error_event(3));
    let frame = tokio::time::timeout(Duration::from_secs(2), body.frame())
        .await
        .unwrap()
        .unwrap()
        .unwrap();
    assert!(
        std::str::from_utf8(frame.data_ref().unwrap())
            .unwrap()
            .contains("id: 3")
    );
    snapshots.send_modify(|snapshot| {
        snapshot
            .sessions
            .0
            .get_mut("session-1")
            .unwrap()
            .activity_details = Some(
            serde_json::from_value(serde_json::json!({
                "kind": "step", "last_activity_at_ms": 123,
            }))
            .unwrap(),
        );
        snapshot
            .sessions
            .0
            .get_mut("other-session")
            .unwrap()
            .is_idle = true;
    });
    let text = next_event_frame(&mut body).await;
    assert!(text.contains("event: activity_changed"), "{text}");
    assert!(text.contains("\"last_activity_at_ms\":123"), "{text}");
    assert!(text.contains("\"seq\":3"), "{text}");
    assert!(!text.lines().any(|line| line.starts_with("id:")), "{text}");
    snapshots.send_modify(|snapshot| {
        snapshot
            .sessions
            .0
            .get_mut("session-1")
            .unwrap()
            .activity_details
            .as_mut()
            .unwrap()
            .last_activity_at_ms = Some(124);
    });
    let text = next_event_frame(&mut body).await;
    assert!(text.contains("\"last_activity_at_ms\":124"), "{text}");
    assert!(text.contains("\"seq\":3"), "{text}");
    // Hard-won: 4b10e3633: old v1 stream clients reject a permission's call ID.
    backend
        .events
        .lock()
        .unwrap()
        .push(mj_store::database::ApiEvent {
            seq: 4,
            session_id: "session-1".into(),
            recorded_at_ms: 10,
            event: mj_store::database::ApiEventData::InputRequired {
                request: Some(permission_request()),
                turn_id: None,
            },
        });
    let text = next_event_frame(&mut body).await;
    assert!(text.contains("event: input_required"), "{text}");
    assert!(
        text.contains("\"tool_permission\":{\"skip\":true}"),
        "{text}"
    );
    let queries = backend.event_queries.lock().unwrap();
    assert_eq!(queries[0].0.workspace_id.as_deref(), Some("default"));
    assert_eq!(queries[0].1, Some(1));
}

async fn next_event_frame(body: &mut Body) -> String {
    let frame = tokio::time::timeout(Duration::from_secs(2), body.frame())
        .await
        .unwrap()
        .unwrap()
        .unwrap();
    std::str::from_utf8(frame.data_ref().unwrap())
        .unwrap()
        .to_owned()
}

#[tokio::test]
async fn event_stream_rejects_an_unknown_session_instead_of_waiting_forever() {
    let backend = Arc::new(FakeBackend::default());
    let (app, _actions, _snapshots, _bundles) = api_app(backend.clone(), |_| {});
    let response = app
        .oneshot(
            bearer(Request::get(
                "/api/v1/events?session_id=session-that-never-existed",
            ))
            .body(Body::empty())
            .unwrap(),
        )
        .await
        .unwrap();

    assert_eq!(response.status(), StatusCode::NOT_FOUND);
    assert!(backend.event_queries.lock().unwrap().is_empty());
}

#[tokio::test]
async fn event_stream_slow_readers_do_not_block_requests_or_shutdown() {
    let backend = Arc::new(FakeBackend::default());
    backend.events.lock().unwrap().extend((1..=200).map(|seq| {
        let mut event = error_event(seq);
        event.event = mj_store::database::ApiEventData::SessionFault {
            reason: mj_core::event_outcome::OutcomeReason::StartupFailed,
            message: "x".repeat(8192),
            command_id: None,
        };
        event
    }));
    let (app, _actions, _snapshots, _bundles) = api_app(backend.clone(), |_| {});
    let stream = app
        .clone()
        .oneshot(
            bearer(Request::get("/api/v1/events?after_seq=0"))
                .body(Body::empty())
                .unwrap(),
        )
        .await
        .unwrap();
    // Fill the bounded delivery channel while leaving the stream unread.
    tokio::task::yield_now().await;
    let response = tokio::time::timeout(
        Duration::from_secs(2),
        app.oneshot(
            bearer(Request::get("/api/v1/sessions"))
                .body(Body::empty())
                .unwrap(),
        ),
    )
    .await
    .unwrap()
    .unwrap();
    assert_eq!(response.status(), StatusCode::OK);
    backend.shutdown.cancel();
    let body = tokio::time::timeout(Duration::from_secs(2), stream.into_body().collect())
        .await
        .unwrap()
        .unwrap()
        .to_bytes();
    assert!(
        body.len() < 200 * 8192,
        "shutdown must not drain the entire unread history"
    );
}

#[tokio::test]
async fn event_stream_without_cursor_starts_at_the_current_frontier() {
    let backend = Arc::new(FakeBackend::default());
    backend.events.lock().unwrap().push(error_event(1));
    let (app, _actions, _snapshots, _bundles) = api_app(backend.clone(), |_| {});
    let response = app
        .oneshot(
            bearer(Request::get("/api/v1/events"))
                .body(Body::empty())
                .unwrap(),
        )
        .await
        .unwrap();
    backend.events.lock().unwrap().push(error_event(2));
    let mut body = response.into_body();
    let activity = next_event_frame(&mut body).await;
    assert!(activity.contains("event: activity_changed"), "{activity}");
    assert!(activity.contains("\"seq\":1"), "{activity}");
    assert!(
        !activity.lines().any(|line| line.starts_with("id:")),
        "{activity}"
    );
    let frame = tokio::time::timeout(Duration::from_secs(2), body.frame())
        .await
        .unwrap()
        .unwrap()
        .unwrap();
    assert!(
        std::str::from_utf8(frame.data_ref().unwrap())
            .unwrap()
            .contains("id: 2")
    );
}

#[tokio::test]
async fn event_stream_rejects_bad_cursors_and_requires_authentication() {
    let backend = Arc::new(FakeBackend::default());
    backend.events.lock().unwrap().push(error_event(1));
    let (app, _actions, _snapshots, _bundles) = api_app(backend, |_| {});
    for (uri, header) in [
        ("/api/v1/events?after_seq=0", "1"),
        ("/api/v1/events", "invalid"),
        ("/api/v1/events?after_seq=2", "2"),
        ("/api/v1/events", "18446744073709551615"),
    ] {
        let response = app
            .clone()
            .oneshot(
                bearer(Request::get(uri))
                    .header("Last-Event-ID", header)
                    .body(Body::empty())
                    .unwrap(),
            )
            .await
            .unwrap();
        assert_eq!(
            response.status(),
            StatusCode::BAD_REQUEST,
            "{uri}, {header}"
        );
    }
    let response = app
        .oneshot(Request::get("/api/v1/events").body(Body::empty()).unwrap())
        .await
        .unwrap();
    assert_eq!(response.status(), StatusCode::UNAUTHORIZED);
}

/// The workspaces the fake store holds.
///
/// It holds one by default, because the interesting case is the other one: an
/// instance with no workspace at all, which is what a fresh `mj -i <name>` is.
struct FakeWorkspaces(Mutex<Vec<mj_core::workspace::WorkspaceRecord>>);

impl FakeWorkspaces {
    fn empty() -> Self {
        Self(Mutex::new(Vec::new()))
    }

    fn record(name: &str) -> mj_core::workspace::WorkspaceRecord {
        mj_core::workspace::WorkspaceRecord {
            id: format!("id-of-{name}"),
            name: name.to_owned(),
            created_at: "now".into(),
            last_opened_at: "now".into(),
            session_count: 0,
        }
    }
}

impl Default for FakeWorkspaces {
    fn default() -> Self {
        Self(Mutex::new(vec![Self::record("existing")]))
    }
}

/// A hand-written backend. Mocking the trait would only re-state its
/// signature; this returns the exact observations each test needs and
/// records what the handlers asked for.
/// The child id the fake backend reports for a spawn.
const SPAWNED_CHILD: &str = "spawned-child-1";

/// A live session actor that reports one view and accepts every command.
/// Hand-written rather than mocked so a handler test runs the real path from
/// the route through the backend to the session's own configuration.
#[derive(Clone)]
struct FakeSession {
    session_id: String,
    view: ManagedSessionView,
    live_rx: Option<watch::Receiver<ManagedSessionView>>,
    submissions: Arc<Mutex<Vec<(String, mj_core::relay::RelayCommand)>>>,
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
    ) -> BoxFuture<'_, AnyResult<mj_core::storage::PromptHistoryPage>> {
        Box::pin(async { Ok(Default::default()) })
    }

    fn session_prompts(
        &self,
    ) -> BoxFuture<'_, AnyResult<Vec<mj_core::storage::PromptHistoryEntry>>> {
        Box::pin(async { Ok(Vec::new()) })
    }

    fn config_result(
        &self,
        _command_id: String,
    ) -> BoxFuture<'_, AnyResult<Option<Option<String>>>> {
        let connected = self.view().connected;
        Box::pin(async move { Ok(connected.then_some(None)) })
    }
    fn clone_box(&self) -> Box<dyn SessionHandleBackend> {
        Box::new(self.clone())
    }
    fn session_id(&self) -> &str {
        &self.session_id
    }
    fn view(&self) -> ManagedSessionView {
        self.live_rx
            .as_ref()
            .map(|rx| rx.borrow().clone())
            .unwrap_or_else(|| self.view.clone())
    }
    fn is_stopped(&self) -> bool {
        false
    }
    fn has_changed(&self) -> AnyResult<bool> {
        match &self.live_rx {
            Some(rx) => Ok(rx.has_changed()?),
            None => Ok(false),
        }
    }
    fn changed(&mut self) -> BoxFuture<'_, AnyResult<ManagedSessionView>> {
        match &mut self.live_rx {
            Some(rx) => Box::pin(async move {
                rx.changed().await?;
                Ok(rx.borrow().clone())
            }),
            None => Box::pin(std::future::pending()),
        }
    }
    fn enqueue_submit(
        &self,
        command_id: String,
        command: mj_core::relay::RelayCommand,
    ) -> BoxFuture<'_, AnyResult<PendingRelaySubmit>> {
        self.submissions.lock().unwrap().push((command_id, command));
        Box::pin(async { Ok(PendingRelaySubmit::new(Box::pin(async { Ok(1) }))) })
    }
    fn enqueue_sync(&self) -> BoxFuture<'_, AnyResult<PendingRelaySync>> {
        Box::pin(async { Ok(PendingRelaySync::new(Box::pin(async { Ok(()) }))) })
    }
    fn respond_elicitation(
        &self,
        _elicitation_id: String,
        _response: mj_core::elicitation::ElicitationResponse,
    ) -> BoxFuture<'_, AnyResult<()>> {
        Box::pin(async { Ok(()) })
    }
    fn stop_background_task(&self, _background_task_id: String) -> BoxFuture<'_, AnyResult<()>> {
        Box::pin(async { Ok(()) })
    }
    fn reviewer(
        &self,
        _role: Option<String>,
        _action: mj_client::session::ReviewerAction,
    ) -> BoxFuture<'_, AnyResult<mj_client::session::ReviewerOutcome>> {
        Box::pin(async { anyhow::bail!("no reviewer in this fake") })
    }
}

struct CapturedSessionMessageRequest {
    sender_session_id: String,
    target_session_id: String,
    text: String,
    request_id: String,
    created_at_ms: i64,
}

type FakeToolDetails =
    BTreeMap<(String, Option<String>, String), mj_core::transcript::ToolCallDetailResult>;

#[derive(Default)]
struct FakeBackend {
    cancelled_starts: Mutex<Vec<String>>,
    live_checkpoint_published_at: Option<String>,
    profile_backend: bool,
    preferred_profiles: terminal_operations::test_profile_backend::RecordedPreferredProfiles,
    cancel_moves: terminal_operations::test_profile_backend::RecordedCancelMoves,
    bundle_calls: Mutex<Option<mpsc::Sender<BundleCall>>>,
    purge_calls: Mutex<Option<mpsc::Sender<PurgeCall>>>,
    wiki_restore_requests: Mutex<Vec<mj_client::daemon::WikiRestoreRequest>>,
    native_history_cursors: Mutex<Vec<Option<(u64, String)>>>,
    login_errors: std::collections::BTreeMap<String, String>,
    /// When set, profile discovery fails with this error.
    profile_discovery_failure: Option<fn() -> anyhow::Error>,
    /// When set, a history write announces itself on the first and waits
    /// for the second before it finishes.
    record_gate: Option<(Arc<tokio::sync::Notify>, Arc<tokio::sync::Notify>)>,
    usage_queries: Mutex<Vec<mj_core::usage::SessionUsageQuery>>,
    usage_result: mj_core::usage::SessionUsageReport,
    workspaces: FakeWorkspaces,
    /// Successive answers to `turn_state`, newest last. The final entry
    /// repeats once exhausted, so a wait loop settles rather than spinning.
    turn_states: Mutex<Vec<Option<TurnState>>>,
    prompt_ordinal: u64,
    prompt_refusal: Option<mj_core::refusal::Refusal>,
    prompts: Mutex<Vec<(String, String)>>,
    message_requests: Mutex<Vec<CapturedSessionMessageRequest>>,
    submissions: Arc<Mutex<Vec<(String, mj_core::relay::RelayCommand)>>>,
    summary: Option<TurnSummary>,
    /// Follow-ups the start handler asked for.
    followups: Mutex<Vec<(String, StartFollowup)>>,
    /// Candidate sets stay distinct to model session and sub-agent scope.
    session_model_candidates: Option<SubagentCandidates>,
    subagent_model_candidates: Option<SubagentCandidates>,
    subagent_configuration: Option<mj_core::config::SubagentConfig>,
    start_status: Option<StartStatus>,
    /// The page and the limit the transcript handler asked for.
    transcript: Mutex<Option<TranscriptPage>>,
    tool_details: FakeToolDetails,
    transcript_limits: Mutex<Vec<usize>>,
    transcript_filters: Mutex<Vec<(Vec<mj_core::transcript::TranscriptRole>, bool)>>,
    history: Option<mj_core::storage::TranscriptHistoryPage>,
    history_cursors: Mutex<Vec<Option<mj_core::storage::TranscriptCursor>>>,
    /// Export answers. `None` stands for a refusal, which is what an
    /// export that cannot be produced looks like to a handler.
    diff: Option<String>,
    diff_options: Mutex<Vec<DiffOptions>>,
    file: Option<mj_checkpoint::archive::FetchedPath>,
    file_pending: bool,
    pushed: Option<PushedBranch>,
    bundle: Option<BundleExport>,
    /// What `export_patch` answers; `None` is a refusal.
    patch: Option<ExportPatch>,
    patch_requests: Mutex<Vec<String>>,
    /// Makes `export_patch` wait forever, and records when its future is dropped.
    patch_pending: Option<Arc<std::sync::atomic::AtomicBool>>,
    bundle_requests: Mutex<Vec<String>>,
    /// Makes `bundle` wait forever, and records when its future is dropped.
    bundle_pending: Option<Arc<std::sync::atomic::AtomicBool>>,
    installation_token: Option<String>,
    /// When set, the diff fails outright rather than being refused.
    diff_fails: bool,
    bundle_fails: bool,
    target_access_missing: bool,
    /// The path the file handler asked the backend for.
    file_paths: Mutex<Vec<(PathBuf, mj_checkpoint::archive::FetchMode)>>,
    file_writes: Mutex<Vec<(PathBuf, Vec<u8>, bool)>>,
    file_write_root: Option<PathBuf>,
    abort_upload_after_read_starts: bool,
    events: Mutex<Vec<mj_store::database::ApiEvent>>,
    /// What the live session actor reports, when this fake has one. The
    /// controller snapshot deliberately disagrees with it in the tests that
    /// set this, which is the lag a configuration change has to survive.
    live_view: Option<ManagedSessionView>,
    live_view_rx: Option<watch::Receiver<ManagedSessionView>>,
    shutdown: tokio_util::sync::CancellationToken,
    /// This server's own upgrade admission, so a test can close it without
    /// closing the process-wide gate every other test shares.
    upgrade_gate: Arc<mj_store::upgrade::Gate>,
    event_queries: Mutex<Vec<(mj_store::database::ApiEventFilter, Option<u64>)>>,
    /// Sub-agent children that have handed back their reports.
    handed_back: BTreeSet<String>,
    /// How often `turn_state` read the store.
    turn_state_reads: std::sync::atomic::AtomicUsize,
    startup_reads: std::sync::atomic::AtomicUsize,
    report_reads: std::sync::atomic::AtomicUsize,
    wait_revision: std::sync::atomic::AtomicU64,
    /// What `subagent_report` answers; tests change it as a report lands.
    child_report: Mutex<Option<(bool, mj_core::subagent::SubagentReport)>>,
}

impl FakeBackend {
    fn next_turn_state(&self) -> Option<TurnState> {
        let mut states = self.turn_states.lock().unwrap();
        if states.len() > 1 {
            states.remove(0)
        } else {
            states.first().cloned().flatten()
        }
    }
}

impl SubagentBackend for FakeBackend {
    fn cancel_start(&self, session_id: String) -> BoxFuture<'_, AnyResult<()>> {
        self.cancelled_starts.lock().unwrap().push(session_id);
        Box::pin(async { Ok(()) })
    }
    fn live_checkpoint_published_at(
        &self,
        _session_id: String,
    ) -> BoxFuture<'_, AnyResult<Option<String>>> {
        let published_at = self.live_checkpoint_published_at.clone();
        Box::pin(async move { Ok(published_at) })
    }
    fn dashboard_backend(&self) -> Option<Arc<dyn DashboardBackend>> {
        self.profile_backend.then(|| {
            Arc::new(terminal_operations::test_profile_backend::ProfileBackend {
                cancel_moves: Arc::clone(&self.cancel_moves),
                preferred_profiles: Arc::clone(&self.preferred_profiles),
            }) as Arc<dyn DashboardBackend>
        })
    }
    fn resolve_suspend_blockers(
        &self,
        session_id: String,
    ) -> BoxFuture<
        '_,
        Result<
            Result<mj_core::suspend_consent::ResolveSuspendBlockersResponse, String>,
            ApiFailure,
        >,
    > {
        Box::pin(async move {
            Ok(Ok(
                mj_core::suspend_consent::ResolveSuspendBlockersResponse {
                    cleared_hidden_paths: vec!["linked/file".into()],
                    moved_worktrees: vec![],
                    skipped_worktrees: vec![],
                    preflight: mj_core::suspend_consent::SuspendPreflight {
                        session_id,
                        ..Default::default()
                    },
                },
            ))
        })
    }

    fn native_agent_history(
        &self,
        _owner: String,
        _child: String,
        before: Option<(u64, String)>,
    ) -> BoxFuture<'_, AnyResult<mj_core::native_agent::NativeAgentHistoryPage>> {
        self.native_history_cursors.lock().unwrap().push(before);
        Box::pin(async {
            Ok(mj_core::native_agent::NativeAgentHistoryPage {
                generation_ordinal: 7,
                items: Vec::new(),
                has_more: true,
            })
        })
    }

    fn create_bundle(
        &self,
        source: String,
        _exact_sources: Option<Vec<String>>,
        discovered: bool,
        _include_project: bool,
        admission: mj_core::upgrade::Work,
    ) -> BoxFuture<
        '_,
        Result<
            Result<crate::server::CreateBundleResponse, crate::server::BundleFailure>,
            ApiFailure,
        >,
    > {
        let calls = self.bundle_calls.lock().unwrap().clone();
        Box::pin(async move {
            let _admission = admission;
            capture_viewer_call(
                &calls.ok_or_else(ApiError::controller_unavailable)?,
                |reply| BundleCall {
                    source,
                    discovered,
                    reply,
                },
            )
            .await
        })
    }

    fn purge_untracked(
        &self,
        request: PurgeUntrackedRequest,
    ) -> BoxFuture<'_, Result<Result<PurgeUntrackedResponse, PurgeUntrackedFailure>, ApiFailure>>
    {
        let calls = self.purge_calls.lock().unwrap().clone();
        Box::pin(async move {
            let unavailable = || ApiFailure::unavailable("the controller is unavailable");
            capture_viewer_call(&calls.ok_or_else(unavailable)?, |reply| PurgeCall {
                request,
                reply,
            })
            .await
            .map_err(|_| unavailable())
        })
    }

    fn wiki_restore(
        &self,
        request: mj_client::daemon::WikiRestoreRequest,
    ) -> BoxFuture<'_, AnyResult<Option<mj_client::daemon::RegisteredSession>>> {
        Box::pin(async move {
            let (_, state) = sample_config_state();
            self.wiki_restore_requests.lock().unwrap().push(request);
            Ok(Some(mj_client::daemon::RegisteredSession {
                session: state.sessions.get("session-1").unwrap().clone(),
                remembered_container_size: Some((
                    "host-1".into(),
                    mj_core::state::HostContainerSize {
                        cpus: 4,
                        memory_bytes: 8192,
                    },
                )),
            }))
        })
    }

    fn session_working_context(
        &self,
        session_id: String,
    ) -> BoxFuture<'_, AnyResult<Option<mj_client::http::SessionWorkingContext>>> {
        Box::pin(async move {
            Ok(
                (session_id == "session-1").then(|| mj_client::http::SessionWorkingContext {
                    cwd: "/remote/project".into(),
                    branch: "detached HEAD".into(),
                }),
            )
        })
    }

    fn session_git_status(
        &self,
        session_id: String,
    ) -> BoxFuture<'_, AnyResult<Option<mj_core::local_git::SessionGitStatus>>> {
        Box::pin(async move {
            Ok(
                (session_id == "session-1").then(|| mj_core::local_git::SessionGitStatus {
                    checkout: "/remote/project".into(),
                    branch: "detached HEAD".into(),
                    ..Default::default()
                }),
            )
        })
    }

    fn tool_call_detail(
        &self,
        session_id: String,
        stable_id: String,
    ) -> BoxFuture<'_, AnyResult<Option<mj_core::transcript::ToolCallDetailResult>>> {
        Box::pin(async move {
            Ok(self
                .tool_details
                .get(&(session_id, None, stable_id))
                .cloned())
        })
    }

    fn native_agent_tool_call_detail(
        &self,
        owner: String,
        child: String,
        stable_id: String,
    ) -> BoxFuture<'_, AnyResult<Option<mj_core::transcript::ToolCallDetailResult>>> {
        Box::pin(async move {
            Ok(self
                .tool_details
                .get(&(owner, Some(child), stable_id))
                .cloned())
        })
    }

    fn profile_login_errors(&self) -> AnyResult<std::collections::BTreeMap<String, String>> {
        Ok(self.login_errors.clone())
    }
    fn usage_report(
        &self,
        query: mj_core::usage::SessionUsageQuery,
    ) -> BoxFuture<'_, AnyResult<mj_core::usage::SessionUsageReport>> {
        self.usage_queries.lock().unwrap().push(query);
        Box::pin(async { Ok(self.usage_result.clone()) })
    }
    fn subagent_config(&self) -> BoxFuture<'_, AnyResult<mj_core::config::SubagentConfig>> {
        Box::pin(async {
            Ok(self
                .subagent_configuration
                .clone()
                .unwrap_or(mj_core::config::SubagentConfig {
                    straightforward: vec![mj_core::config::SubagentChoice {
                        model: "kimi-code/k3".into(),
                        effort: None,
                    }],
                    subtle: vec![mj_core::config::SubagentChoice {
                        model: "kimi-code/k3".into(),
                        effort: None,
                    }],
                    ..Default::default()
                }))
        })
    }

    fn github_token(
        &self,
        _owner: Option<String>,
        _repositories: Vec<(String, String)>,
    ) -> BoxFuture<'_, AnyResult<String>> {
        let token = self.installation_token.clone();
        Box::pin(async move {
            token.ok_or_else(|| {
                anyhow::anyhow!(
                    "GitHub App credentials are not configured; set [github.app] in config.toml"
                )
            })
        })
    }

    fn wait_revision(&self, _: &str) -> AnyResult<Option<u64>> {
        Ok(Some(
            self.wait_revision.load(std::sync::atomic::Ordering::SeqCst),
        ))
    }

    fn transcript_history(
        &self,
        _session_id: String,
        before: Option<mj_core::storage::TranscriptCursor>,
    ) -> BoxFuture<'_, AnyResult<mj_core::storage::TranscriptHistoryPage>> {
        Box::pin(async move {
            self.history_cursors.lock().unwrap().push(before);
            self.history
                .clone()
                .ok_or_else(|| anyhow::anyhow!("history unavailable"))
        })
    }
    fn events(
        &self,
        filter: mj_store::database::ApiEventFilter,
        after_seq: Option<u64>,
    ) -> BoxFuture<'_, AnyResult<mj_store::database::ApiEventPage>> {
        Box::pin(async move {
            self.event_queries
                .lock()
                .unwrap()
                .push((filter.clone(), after_seq));
            let events = self.events.lock().unwrap();
            let latest_seq = events.last().map_or(0, |e| e.seq);
            let cursor = after_seq.unwrap_or(latest_seq);
            let page: Vec<_> = events
                .iter()
                .filter(|e| {
                    e.seq > cursor
                        && filter
                            .session_id
                            .as_ref()
                            .is_none_or(|id| id == &e.session_id)
                })
                .take(200)
                .cloned()
                .collect();
            Ok(mj_store::database::ApiEventPage {
                next_after_seq: page.last().map_or(latest_seq.max(cursor), |e| e.seq),
                latest_seq,
                events: page,
            })
        })
    }

    fn profile_config(
        &self,
        _profile: String,
        _model: Option<String>,
        _refresh: bool,
    ) -> BoxFuture<'_, AnyResult<mj_core::worker_launch::ProfileConfig>> {
        let failure = self.profile_discovery_failure;
        Box::pin(async move {
            if let Some(failure) = failure {
                return Err(failure());
            }
            Ok(mj_core::worker_launch::ProfileConfig {
                model: Some("kimi-code/k3".into()),
                models: vec![mj_core::acp::SessionConfigChoice {
                    value: "kimi-code/k3".into(),
                    name: "K3".into(),
                    description: None,
                }],
                efforts: vec![mj_core::acp::SessionConfigChoice {
                    value: "high".into(),
                    name: "High".into(),
                    description: None,
                }],
                observed_at: 1,
            })
        })
    }

    /// The parent's own profile, offering what `profile_config` reports.
    fn subagent_candidates(
        &self,
        parent_profile: String,
    ) -> BoxFuture<'_, AnyResult<SubagentCandidates>> {
        let model_candidates = self.subagent_model_candidates.clone();
        Box::pin(async move {
            if let Some(candidates) = model_candidates {
                return Ok(candidates);
            }
            let choices = self
                .profile_config(parent_profile.clone(), None, false)
                .await?;
            Ok(SubagentCandidates {
                offered: vec![SubagentCandidate {
                    profile_id: parent_profile,
                    harness: mj_core::config::HarnessKind::Codex,
                    choices,
                    quota: crate::server::api::CandidateQuota::Unknown,
                    may_consume_credits: false,
                    unhealthy: Default::default(),
                    cache_identity: None,
                }],
                unavailable: Vec::new(),
            })
        })
    }

    fn session_profile_candidates(&self) -> BoxFuture<'_, AnyResult<SubagentCandidates>> {
        let candidates = self.session_model_candidates.clone();
        Box::pin(async move {
            candidates.ok_or_else(|| anyhow::anyhow!("session profile candidates are unavailable"))
        })
    }

    fn session_handle(
        &self,
        session_id: String,
    ) -> BoxFuture<'_, AnyResult<Option<SessionHandle>>> {
        let view = self.live_view.clone();
        let live_rx = self.live_view_rx.clone();
        Box::pin(async move {
            if let Some(live_rx) = live_rx {
                let view = live_rx.borrow().clone();
                return Ok(Some(SessionHandle::new(FakeSession {
                    session_id,
                    view,
                    live_rx: Some(live_rx),
                    submissions: self.submissions.clone(),
                })));
            }
            Ok(view.map(|view| {
                SessionHandle::new(FakeSession {
                    session_id,
                    view,
                    live_rx: None,
                    submissions: self.submissions.clone(),
                })
            }))
        })
    }
    fn prompt(&self, session_id: String, text: String) -> BoxFuture<'_, AnyResult<u64>> {
        Box::pin(async move {
            self.prompts.lock().unwrap().push((session_id, text));
            match &self.prompt_refusal {
                Some(refusal) => Err(refusal.clone().into()),
                None => Ok(self.prompt_ordinal),
            }
        })
    }
    fn record_user_prompt(
        &self,
        _session_id: String,
        _command_id: String,
        _text: String,
    ) -> BoxFuture<'_, ()> {
        Box::pin(async move {
            if let Some((started, release)) = &self.record_gate {
                started.notify_one();
                release.notified().await;
            }
        })
    }
    fn resolve_message_target(&self, requested_id: String) -> BoxFuture<'_, AnyResult<String>> {
        Box::pin(async move { Ok(requested_id) })
    }
    fn deliver_message(
        &self,
        sender_session_id: String,
        target_session_id: String,
        text: String,
        request_id: String,
        created_at_ms: i64,
    ) -> BoxFuture<'_, AnyResult<SessionMessageResponse>> {
        self.message_requests
            .lock()
            .unwrap()
            .push(CapturedSessionMessageRequest {
                sender_session_id,
                target_session_id: target_session_id.clone(),
                text,
                request_id,
                created_at_ms,
            });
        Box::pin(async move {
            Ok(SessionMessageResponse {
                session_id: target_session_id,
                via: "mailbox".into(),
                mailbox_delivery: None,
                note: None,
                turn_id: None,
                managed_child: false,
                event_key: None,
                uncertain_reason: None,
            })
        })
    }
    fn turn_state(&self, _session_id: String) -> BoxFuture<'_, AnyResult<Option<TurnState>>> {
        self.turn_state_reads
            .fetch_add(1, std::sync::atomic::Ordering::SeqCst);
        Box::pin(async { Ok(self.next_turn_state()) })
    }
    fn subagent_report(
        &self,
        _session_id: String,
    ) -> BoxFuture<'_, AnyResult<Option<(bool, mj_core::subagent::SubagentReport)>>> {
        self.report_reads
            .fetch_add(1, std::sync::atomic::Ordering::SeqCst);
        Box::pin(async { Ok(self.child_report.lock().unwrap().clone()) })
    }
    fn subagent_handed_back(&self, child_session_id: String) -> BoxFuture<'_, AnyResult<bool>> {
        Box::pin(async move { Ok(self.handed_back.contains(&child_session_id)) })
    }
    fn turn_summary(
        &self,
        _session_id: String,
        _turn: TurnSpan,
    ) -> BoxFuture<'_, AnyResult<TurnSummary>> {
        Box::pin(async {
            self.summary
                .clone()
                .context("this fake has no turn summary")
        })
    }
    fn start_subagent(
        &self,
        request: mj_session_types::RegisterSubagentRequest,
    ) -> BoxFuture<'_, AnyResult<mj_core::subagent::SubagentRecord>> {
        Box::pin(async move {
            Ok(mj_core::subagent::SubagentRecord {
                task_type: None,
                spawn_worktree: None,
                resume_with_parent: false,
                kind: mj_core::subagent::SubagentKind::Worker,
                reviewer_launch: None,
                child_session_id: SPAWNED_CHILD.to_owned(),
                parent_session_id: request.parent_session_id,
                task_name: request.task_name,
                profile_id: request.profile_id,
                model: request.model,
                effort: request.effort,
                working_directory: request.working_directory,
                initial_prompt: request.initial_prompt,
                request_key: request.request_key,
                created_at: "2026-09-18T00:00:00Z".to_owned(),
                noticed_turn: None,
                reported_finish: None,
                handback_tool: false,
                orchestrator: false,
            })
        })
    }
    fn start_followup(
        &self,
        session_id: String,
        followup: StartFollowup,
    ) -> BoxFuture<'_, AnyResult<()>> {
        Box::pin(async move {
            self.followups.lock().unwrap().push((session_id, followup));
            Ok(())
        })
    }
    fn start_status(&self, _session_id: String) -> BoxFuture<'_, AnyResult<Option<StartStatus>>> {
        self.startup_reads
            .fetch_add(1, std::sync::atomic::Ordering::SeqCst);
        Box::pin(async { Ok(self.start_status.clone()) })
    }
    fn transcript(
        &self,
        _session_id: String,
        _after_seq: u64,
        limit: usize,
        roles: Vec<mj_core::transcript::TranscriptRole>,
        finished_only: bool,
    ) -> BoxFuture<'_, AnyResult<Option<TranscriptPage>>> {
        Box::pin(async move {
            self.transcript_limits.lock().unwrap().push(limit);
            self.transcript_filters
                .lock()
                .unwrap()
                .push((roles, finished_only));
            Ok(self.transcript.lock().unwrap().clone())
        })
    }
    fn diff(
        &self,
        _session_id: String,
        options: DiffOptions,
    ) -> BoxFuture<'_, Result<String, ExportError>> {
        Box::pin(async move {
            self.diff_options.lock().unwrap().push(options);
            if self.diff_fails {
                return Err(ExportError::Failed(anyhow::anyhow!("git exploded")));
            }
            self.diff
                .clone()
                .ok_or_else(|| ExportError::Refused("this session has no live target".into()))
        })
    }
    fn read_file(
        &self,
        _session_id: String,
        path: PathBuf,
        mode: mj_checkpoint::archive::FetchMode,
    ) -> BoxFuture<'_, Result<mj_checkpoint::archive::FetchedPath, ExportError>> {
        Box::pin(async move {
            self.file_paths.lock().unwrap().push((path, mode));
            if self.file_pending {
                std::future::pending::<()>().await;
            }
            self.file
                .clone()
                .ok_or_else(|| ExportError::Refused("this session has no live target".into()))
        })
    }
    fn write_file(
        &self,
        _session_id: String,
        path: PathBuf,
        body: UploadBody,
        expected_len: Option<u64>,
        overwrite: bool,
    ) -> BoxFuture<'_, Result<u64, ExportError>> {
        let root = self.file_write_root.clone();
        let abort_after_read = self.abort_upload_after_read_starts;
        Box::pin(async move {
            let (mut reader, abort) = body.into_parts();
            if abort_after_read {
                let first_read_done = Arc::new(tokio::sync::Notify::new());
                let notify = first_read_done.clone();
                let transfer = mj_core::runtime::spawn_blocking(move || {
                    let mut buf = [0u8; 64];
                    let first = reader.read(&mut buf)?;
                    assert!(first > 0, "expected initial chunk before blocking");
                    notify.notify_one();
                    // Blocks in UploadChannelReader::read until `abort()` fires.
                    reader.read(&mut buf)
                });
                first_read_done.notified().await;
                abort();
                let outcome = transfer
                    .await
                    .map_err(|error| ExportError::Failed(error.into()))?;
                let err = outcome.expect_err("abort must unblock reader with an error");
                assert_eq!(err.kind(), std::io::ErrorKind::Interrupted);
                return Err(ExportError::Failed(anyhow::anyhow!(
                    "simulated workspace barrier failure"
                )));
            }
            if let Some(root) = root {
                return mj_core::runtime::spawn_blocking(move || {
                    mj_checkpoint::archive::write_session_file_from_reader(
                        &root,
                        &path,
                        &mut *reader,
                        expected_len,
                        overwrite,
                    )
                    .map_err(|error| match error {
                        mj_checkpoint::archive::SessionExportError::Refused(msg) => {
                            ExportError::Refused(msg)
                        }
                        mj_checkpoint::archive::SessionExportError::Failed(err) => {
                            ExportError::Failed(err)
                        }
                    })
                })
                .await
                .map_err(|error| ExportError::Failed(error.into()))?;
            }
            let bytes = mj_core::runtime::spawn_blocking(move || {
                let mut bytes = Vec::new();
                reader.read_to_end(&mut bytes)?;
                Ok::<_, std::io::Error>(bytes)
            })
            .await
            .map_err(|error| ExportError::Failed(error.into()))?
            .map_err(|error| ExportError::Failed(error.into()))?;
            let len = bytes.len() as u64;
            self.file_writes
                .lock()
                .unwrap()
                .push((path, bytes, overwrite));
            Ok(len)
        })
    }
    fn push_branch(
        &self,
        _session_id: String,
        branch: String,
    ) -> BoxFuture<'_, Result<PushedBranch, ExportError>> {
        Box::pin(async move {
            if self.target_access_missing {
                return Err(missing_target_access_error());
            }
            self.pushed
                .clone()
                .map(|pushed| PushedBranch { branch, ..pushed })
                .ok_or_else(|| ExportError::Refused("this session is running a turn".into()))
        })
    }
    fn list_workspaces(
        &self,
    ) -> BoxFuture<'_, AnyResult<Vec<mj_core::workspace::WorkspaceRecord>>> {
        Box::pin(async { Ok(self.workspaces.0.lock().unwrap().clone()) })
    }
    fn workspace(
        &self,
        id: String,
    ) -> BoxFuture<'_, AnyResult<Option<mj_core::workspace::WorkspaceRecord>>> {
        Box::pin(async move {
            Ok(self
                .workspaces
                .0
                .lock()
                .unwrap()
                .iter()
                .find(|workspace| workspace.id == id)
                .cloned())
        })
    }
    fn create_workspace(
        &self,
        name: String,
    ) -> BoxFuture<'_, AnyResult<mj_core::workspace::WorkspaceRecord>> {
        Box::pin(async move {
            let mut workspaces = self.workspaces.0.lock().unwrap();
            if let Some(existing) = workspaces
                .iter()
                .find(|workspace| workspace.name.eq_ignore_ascii_case(&name))
            {
                return Ok(existing.clone());
            }
            let created = FakeWorkspaces::record(&name);
            workspaces.push(created.clone());
            Ok(created)
        })
    }
    fn export_patch(&self, session_id: String) -> BoxFuture<'_, Result<ExportPatch, ExportError>> {
        Box::pin(async move {
            self.patch_requests.lock().unwrap().push(session_id);
            if let Some(dropped) = &self.patch_pending {
                struct Dropped(Arc<std::sync::atomic::AtomicBool>);
                impl Drop for Dropped {
                    fn drop(&mut self) {
                        self.0.store(true, std::sync::atomic::Ordering::Release);
                    }
                }
                let _dropped = Dropped(dropped.clone());
                std::future::pending::<()>().await;
            }
            self.patch
                .clone()
                .ok_or_else(|| ExportError::Refused("this session has no checkpoint".into()))
        })
    }
    fn bundle(&self, session_id: String) -> BoxFuture<'_, Result<BundleExport, ExportError>> {
        Box::pin(async move {
            self.bundle_requests.lock().unwrap().push(session_id);
            if let Some(dropped) = &self.bundle_pending {
                struct Dropped(Arc<std::sync::atomic::AtomicBool>);
                impl Drop for Dropped {
                    fn drop(&mut self) {
                        self.0.store(true, std::sync::atomic::Ordering::Release);
                    }
                }
                let _dropped = Dropped(dropped.clone());
                std::future::pending::<()>().await;
            }
            if self.target_access_missing {
                return Err(missing_target_access_error());
            }
            if self.bundle_fails {
                return Err(ExportError::Failed(anyhow::anyhow!(
                    "checkpoint storage failed"
                )));
            }
            self.bundle
                .clone()
                .ok_or_else(|| ExportError::Refused("no commits beyond the session base".into()))
        })
    }
}

/// Returns the snapshot sender alongside the router: dropping it closes the
/// watch channel, which the wait loop correctly treats as the controller
/// going away.
/// The choices a running session offers, as a live view the fake reports.
fn live_view(model: &str, efforts: &[&str]) -> ManagedSessionView {
    let materialized = mj_core::state::MaterializedSession::empty("session-1");
    let mut operational =
        mj_core::relay::RelaySnapshot::new("session-1".into()).operational_state();
    operational.config_options = serde_json::from_value(serde_json::json!([
        {"id": "model", "name": "Model", "category": "model", "type": "select",
         "currentValue": model,
         "options": [{"value": "slow", "name": "Slow"}, {"value": "flash", "name": "Flash"}]},
        {"id": "thinking", "name": "Effort", "category": "thought_level", "type": "select",
         "currentValue": efforts[0],
         "options": efforts.iter().map(|value| serde_json::json!({"value": value, "name": value})).collect::<Vec<_>>()},
    ]))
    .expect("the fixture describes selects the schema accepts");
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

#[tokio::test]
async fn live_sync_session_detail_reports_published_time() {
    let backend = Arc::new(FakeBackend {
        live_checkpoint_published_at: Some("2026-12-03T20:00:00Z".into()),
        ..FakeBackend::default()
    });
    let (app, _actions, _snapshot_tx, _bundles) = api_app(backend, |_| {});
    let response = app
        .oneshot(
            bearer(Request::get("/api/v1/sessions/session-1"))
                .body(Body::empty())
                .unwrap(),
        )
        .await
        .unwrap();
    assert_eq!(response.status(), StatusCode::OK);
    let detail = json_body(response).await;
    assert_eq!(
        detail["live_checkpoint_published_at"],
        "2026-12-03T20:00:00Z"
    );
}

// Hard-won: d01553c0: successful configuration changes disappeared while the session snapshot lagged.
#[tokio::test]
async fn session_detail_keeps_the_setter_configuration_while_the_snapshot_lags() {
    let backend = Arc::new(FakeBackend {
        live_view: Some(live_view("flash", &["max", "high"])),
        ..FakeBackend::default()
    });
    let (app, _actions, _snapshot_tx, _bundles) = api_app(backend, |snapshot| {
        snapshot.sessions[0].capabilities.set_config = true;
        snapshot.sessions[0].config_options = crate::server::session_config_view(
            mj_core::config::HarnessKind::Codex,
            &live_view("slow", &["high"]).snapshot.unwrap().operational,
        );
    });

    let response = app
        .clone()
        .oneshot(
            bearer(Request::patch("/api/v1/sessions/session-1/config"))
                .header(CONTENT_TYPE, "application/json")
                .body(Body::from(r#"{"key":"effort","value":"max"}"#))
                .unwrap(),
        )
        .await
        .unwrap();
    assert_eq!(response.status(), StatusCode::OK);
    let applied = json_body(response).await;

    let response = app
        .oneshot(
            bearer(Request::get("/api/v1/sessions/session-1"))
                .body(Body::empty())
                .unwrap(),
        )
        .await
        .unwrap();
    assert_eq!(response.status(), StatusCode::OK);
    let detail = json_body(response).await;
    let options = detail["config_options"].as_array().unwrap();
    for (key, current) in [("model", "flash"), ("effort", "max")] {
        let option = options.iter().find(|option| option["key"] == key).unwrap();
        assert_eq!(option["current"], current);
    }
    assert_eq!(detail["config_options"], applied["config_options"]);
}

// Hard-won: #1209: session detail hid provisioning progress and stale readiness when the worker went offline.
#[tokio::test]
async fn session_detail_reports_lifecycle_and_disconnected_worker() {
    let mut view = live_view("flash", &["high", "max"]);
    view.connected = false;
    view.error = Some(mj_client::session::ViewError::Unreachable(
        "connection refused at /private/worker.sock".into(),
    ));
    let backend = Arc::new(FakeBackend {
        live_view: Some(view),
        ..FakeBackend::default()
    });
    let (app, _actions, snapshot_tx, _bundles) = api_app(backend, |snapshot| {
        use crate::server::{ViewerOperation, ViewerOperationKind, ViewerOperationStage};
        let session = &mut snapshot.sessions[0];
        session.relay_state = Some(RelayState::Disconnected);
        session.operation = Some(Box::new(ViewerOperation {
            id: "create-1".into(),
            session_id: session.id.clone(),
            kind: ViewerOperationKind::Create,
            started_at_epoch_seconds: 100,
            stages: vec![ViewerOperationStage {
                label: "Sync".into(),
                started_at_epoch_seconds: 110,
            }],
            notice: Some("sync failed at /private/worker.sock".into()),
            cancellable: true,
        }));
    });
    let get = |path| bearer(Request::get(path)).body(Body::empty()).unwrap();
    let path = "/api/v1/sessions/session-1";
    let response = app.clone().oneshot(get(path)).await.unwrap();
    assert_eq!(response.status(), StatusCode::OK);
    let detail = json_body(response).await;
    assert_eq!(
        detail["relay"],
        serde_json::json!({"state": "disconnected"})
    );
    assert_eq!(detail["operation"]["kind"], "create");
    assert_eq!(detail["operation"]["started_at_epoch_seconds"], 100);
    assert_eq!(
        detail["operation"]["stages"],
        serde_json::json!([
            {"label": "Sync", "started_at_epoch_seconds": 110}
        ])
    );
    assert!(detail["operation"].get("notice").is_none());

    snapshot_tx.send_modify(|snapshot| {
        let session = &mut snapshot.sessions[0];
        session.operation = None;
        session.relay_state = Some(RelayState::Unreachable);
        session.is_idle = false;
        session.activity_state = Some(mj_core::activity::while_disconnected(
            mj_core::state::MaterializedExecutionState::Idle,
            Some(120_000),
        ));
        session.capabilities.set_config = true;
    });
    let response = app.clone().oneshot(get(path)).await.unwrap();
    assert_eq!(response.status(), StatusCode::OK);
    let detail = json_body(response).await;
    assert_eq!(detail["relay"], serde_json::json!({"state": "unreachable"}));
    assert!(detail.get("operation").is_none());
    assert_eq!(detail["is_idle"], false);
    assert_eq!(detail["chat_phase"], "idle");
    assert_eq!(detail["activity_state"]["state"], "unknown");
    assert!(
        detail["config_options"]
            .as_array()
            .unwrap()
            .iter()
            .any(|option| { option["key"] == "effort" && option["current"] == "high" })
    );
    let list = json_body(app.clone().oneshot(get("/api/v1/sessions")).await.unwrap()).await;
    assert!(list["sessions"][0].get("relay").is_none());

    let response = app
        .oneshot(
            bearer(Request::patch("/api/v1/sessions/session-1/config"))
                .header(CONTENT_TYPE, "application/json")
                .body(Body::from(r#"{"key":"effort","value":"max"}"#))
                .unwrap(),
        )
        .await
        .unwrap();
    assert_eq!(response.status(), StatusCode::CONFLICT);
    let body = json_body(response).await;
    assert!(
        body["error"]
            .as_str()
            .unwrap()
            .contains("configuration connection failed")
    );
}

/// A model change replaces the effort catalogue at once, while the controller
/// snapshot still carries the previous model's choices for a while. Validating
/// the next change against the snapshot refused an effort the session does
/// offer (#1091).
// Hard-won: 410836fe: a valid effort was rejected using stale choices after a model change.
#[tokio::test]
async fn an_effort_the_live_session_offers_is_accepted_while_the_snapshot_still_lags() {
    let backend = Arc::new(FakeBackend {
        live_view: Some(live_view("flash", &["low", "high", "max"])),
        ..FakeBackend::default()
    });
    let (app, _actions, _snapshot_tx, _bundles) = api_app(backend, |snapshot| {
        snapshot.sessions[0].capabilities.set_config = true;
        // What the previous model offered, which is all the snapshot knows.
        snapshot.sessions[0].config_options = vec![super::super::ViewerConfigOption {
            key: "effort".into(),
            label: "effort".into(),
            current: Some("low".into()),
            choices: ["low", "high"]
                .into_iter()
                .map(|value| super::super::ViewerConfigChoice {
                    value: value.into(),
                    name: value.into(),
                    description: None,
                })
                .collect(),
        }];
    });

    let response = app
        .clone()
        .oneshot(
            bearer(Request::patch("/api/v1/sessions/session-1/config"))
                .header(CONTENT_TYPE, "application/json")
                .body(Body::from(r#"{"key":"effort","value":"max"}"#))
                .unwrap(),
        )
        .await
        .unwrap();
    assert_eq!(
        response.status(),
        StatusCode::OK,
        "the value the model just selected offers must not be refused"
    );
    let body = json_body(response).await;
    let effort = body["config_options"]
        .as_array()
        .expect("the answer lists the session's options")
        .iter()
        .find(|option| option["key"] == "effort")
        .expect("effort is one of them")
        .clone();
    assert_eq!(
        effort["choices"]
            .as_array()
            .unwrap()
            .iter()
            .map(|choice| choice["value"].as_str().unwrap().to_owned())
            .collect::<Vec<_>>(),
        vec!["low", "high", "max"],
        "the answer reports the live choices, not the snapshot's"
    );

    // Neither list offers this one, so the refusal stands.
    let response = app
        .oneshot(
            bearer(Request::patch("/api/v1/sessions/session-1/config"))
                .header(CONTENT_TYPE, "application/json")
                .body(Body::from(r#"{"key":"effort","value":"extreme"}"#))
                .unwrap(),
        )
        .await
        .unwrap();
    assert_eq!(response.status(), StatusCode::BAD_REQUEST);
}

fn api_app(
    backend: Arc<FakeBackend>,
    adjust: impl FnOnce(&mut ViewerSnapshot),
) -> (
    axum::Router,
    mpsc::Receiver<ControllerRequest>,
    watch::Sender<ViewerSnapshot>,
    mpsc::Receiver<BundleCall>,
) {
    api_app_with_preferences(backend, adjust, absent_preferences_path())
}

/// A path that cannot hold fast-start preferences, so a test that does not
/// name one never reads the developer's real `go.json`. The directory does not
/// exist, which is the ordinary "nothing saved yet" case.
fn absent_preferences_path() -> PathBuf {
    use std::sync::atomic::{AtomicU64, Ordering};
    static SEQ: AtomicU64 = AtomicU64::new(0);
    std::env::temp_dir()
        .join(format!(
            "mjolnir-api-options-{}-{}",
            std::process::id(),
            SEQ.fetch_add(1, Ordering::Relaxed)
        ))
        .join("go.json")
}

fn api_app_with_preferences(
    backend: Arc<FakeBackend>,
    adjust: impl FnOnce(&mut ViewerSnapshot),
    preferences_path: PathBuf,
) -> (
    axum::Router,
    mpsc::Receiver<ControllerRequest>,
    watch::Sender<ViewerSnapshot>,
    mpsc::Receiver<BundleCall>,
) {
    api_app_with_worker_check(backend, adjust, preferences_path, None)
}

fn api_app_with_worker_check(
    backend: Arc<FakeBackend>,
    adjust: impl FnOnce(&mut ViewerSnapshot),
    preferences_path: PathBuf,
    worker_check: Option<crate::server::WorkerSourceCheck>,
) -> (
    axum::Router,
    mpsc::Receiver<ControllerRequest>,
    watch::Sender<ViewerSnapshot>,
    mpsc::Receiver<BundleCall>,
) {
    let (app, actions, snapshot, bundles, _client_state) =
        api_app_with_client_state(backend, adjust, preferences_path, worker_check);
    (app, actions, snapshot, bundles)
}

fn api_app_with_client_state(
    backend: Arc<FakeBackend>,
    adjust: impl FnOnce(&mut ViewerSnapshot),
    preferences_path: PathBuf,
    worker_check: Option<crate::server::WorkerSourceCheck>,
) -> (
    axum::Router,
    mpsc::Receiver<ControllerRequest>,
    watch::Sender<ViewerSnapshot>,
    mpsc::Receiver<BundleCall>,
    mpsc::Receiver<PurgeCall>,
) {
    let (options, actions, snapshots, bundles, client_state) =
        api_options_with_client_state(backend, adjust, preferences_path, worker_check);
    (router(options), actions, snapshots, bundles, client_state)
}

fn api_options_with_client_state(
    backend: Arc<FakeBackend>,
    adjust: impl FnOnce(&mut ViewerSnapshot),
    preferences_path: PathBuf,
    worker_check: Option<crate::server::WorkerSourceCheck>,
) -> (
    ServerOptions,
    mpsc::Receiver<ControllerRequest>,
    watch::Sender<ViewerSnapshot>,
    mpsc::Receiver<BundleCall>,
    mpsc::Receiver<PurgeCall>,
) {
    let (config, state) = sample_config_state();
    // The sample record carries a recorded error. It is left in place: a
    // session-scoped error must not answer a wait about one turn, so every
    // wait test below runs against a session that is carrying one.
    let mut snapshot = ViewerSnapshot::from_config_state(&config, &state, 1);
    // The fake viewer represents an attached idle worker unless overridden.
    snapshot.sessions[0].activity_state = Some(mj_core::activity::ActivityState::default());
    adjust(&mut snapshot);
    let (snapshot_tx, snapshot_rx) = watch::channel(snapshot);
    let (_conversation_tx, conversation_rx) =
        watch::channel(mj_core::snapshot_map::SnapshotMap::new());
    let (action_tx, action_rx) = mpsc::channel(8);
    let browser = super::super::tests::test_browser_source(snapshot_rx.clone());
    let mut options = ServerOptions::new(
        "127.0.0.1:0".parse().unwrap(),
        snapshot_rx,
        conversation_rx,
        ServerRequests { action_tx },
        browser,
    )
    .unwrap()
    .with_test_credentials("123456", b"01234567890123456789012345678901");
    options.shutdown = backend.shutdown.clone();
    options.set_upgrade_gate(backend.upgrade_gate.clone());
    let (bundle_calls, bundle_rx) = mpsc::channel(8);
    let (purge_calls, client_state_rx) = mpsc::channel(8);
    *backend.bundle_calls.lock().unwrap() = Some(bundle_calls);
    *backend.purge_calls.lock().unwrap() = Some(purge_calls);
    options.set_subagent_backend(backend);
    options.set_preferences_path(preferences_path);
    if let Some(check) = worker_check {
        options.set_worker_source_check(check);
    }
    (options, action_rx, snapshot_tx, bundle_rx, client_state_rx)
}

fn bearer(request: axum::http::request::Builder) -> axum::http::request::Builder {
    request.header(AUTHORIZATION, "Bearer test-api-token")
}

async fn login_cookie(app: &axum::Router) -> String {
    let response = app
        .clone()
        .oneshot(
            Request::post("/auth/session")
                .header(CONTENT_TYPE, "application/json")
                .body(Body::from(r#"{"code":"123456"}"#))
                .unwrap(),
        )
        .await
        .unwrap();
    assert_eq!(response.status(), StatusCode::NO_CONTENT);
    response
        .headers()
        .get(SET_COOKIE)
        .unwrap()
        .to_str()
        .unwrap()
        .split(';')
        .next()
        .unwrap()
        .to_owned()
}

async fn json_body(response: Response) -> serde_json::Value {
    let body = response.into_body().collect().await.unwrap().to_bytes();
    serde_json::from_slice(&body).unwrap()
}

#[tokio::test]
async fn http_prove_uses_only_the_loopback_token_and_rejects_invalid_nonces() {
    const TOKEN: &str = "loopback-only-token";
    let nonce = "0123456789abcdef".repeat(4);
    for loopback in [true, false] {
        let (mut options, _actions, _snapshot, _bundles, _client_state) =
            api_options_with_client_state(
                Arc::new(FakeBackend::default()),
                |_| {},
                absent_preferences_path(),
                None,
            );
        if loopback {
            options.set_loopback_token(TOKEN.into());
        }
        let app = router(options);
        let response = app
            .clone()
            .oneshot(
                Request::get(format!("/api/v1/prove?nonce={nonce}"))
                    .body(Body::empty())
                    .unwrap(),
            )
            .await
            .unwrap();
        assert_eq!(response.headers()[API_VERSION_HEADER], API_VERSION);
        if loopback {
            assert_eq!(response.status(), StatusCode::OK);
            assert_eq!(response.headers()[CACHE_CONTROL], "no-store");
            let body = json_body(response).await;
            assert!(mj_client::http::verify_http_api_proof(
                TOKEN,
                &nonce,
                body["mac"].as_str().unwrap()
            ));
            for bad in ["", "123", "gggggggggggggggggggggggggggggggg"] {
                let response = app
                    .clone()
                    .oneshot(
                        Request::get(format!("/api/v1/prove?nonce={bad}"))
                            .body(Body::empty())
                            .unwrap(),
                    )
                    .await
                    .unwrap();
                assert_eq!(response.status(), StatusCode::BAD_REQUEST);
            }
        } else {
            assert_eq!(response.status(), StatusCode::NOT_FOUND);
            let malformed = app
                .oneshot(
                    Request::get("/api/v1/prove?nonce=x&nonce=y")
                        .body(Body::empty())
                        .unwrap(),
                )
                .await
                .unwrap();
            assert_eq!(malformed.status(), StatusCode::NOT_FOUND);
        }
    }
}

#[tokio::test]
async fn the_api_refuses_an_unauthenticated_caller_and_still_names_its_version() {
    let (app, _actions, _snapshot_tx, _bundles) = api_app(Arc::new(FakeBackend::default()), |_| {});

    let response = app
        .clone()
        .oneshot(
            Request::get("/api/v1/sessions")
                .body(Body::empty())
                .unwrap(),
        )
        .await
        .unwrap();
    assert_eq!(response.status(), StatusCode::UNAUTHORIZED);
    assert_eq!(
        response.headers().get(API_VERSION_HEADER).unwrap(),
        API_VERSION,
        "a client must be able to tell a wrong token from a wrong server"
    );
    assert_eq!(response.headers().get(CACHE_CONTROL).unwrap(), "no-store");

    let response = app
        .clone()
        .oneshot(
            Request::get("/api/v1/sessions")
                .header(AUTHORIZATION, "Bearer wrong-token")
                .body(Body::empty())
                .unwrap(),
        )
        .await
        .unwrap();
    assert_eq!(response.status(), StatusCode::UNAUTHORIZED);
}

#[test]
fn closing_supersedes_a_failed_initial_configuration() {
    let observation = WaitObservation {
        lifecycle: Some(ViewerLifecycleCategory::Suspending),
        start_status: Some(StartStatus::Failed {
            message: "bad model".into(),
        }),
        ..Default::default()
    };
    assert_eq!(
        resolve_wait(&observation, &WaitRequest::default())
            .unwrap()
            .outcome,
        WaitOutcome::Stopped
    );
}

#[tokio::test]
async fn either_the_bearer_token_or_the_viewer_cookie_lists_sessions() {
    let (app, _actions, _snapshot_tx, _bundles) = api_app(Arc::new(FakeBackend::default()), |_| {});
    let cookie = login_cookie(&app).await;

    for request in [
        bearer(Request::get("/api/v1/sessions")),
        Request::get("/api/v1/sessions").header(COOKIE, cookie),
    ] {
        let response = app
            .clone()
            .oneshot(request.body(Body::empty()).unwrap())
            .await
            .unwrap();
        assert_eq!(response.status(), StatusCode::OK);
        assert_eq!(
            response.headers().get(API_VERSION_HEADER).unwrap(),
            API_VERSION
        );
        let body = json_body(response).await;
        assert_eq!(body["sessions"][0]["id"], "session-1");
    }
}

#[tokio::test]
async fn viewer_cookie_reaches_profile_query_backend() {
    let (app, _, _, _) = api_app(
        Arc::new(FakeBackend {
            profile_backend: true,
            ..Default::default()
        }),
        |_| {},
    );
    let cookie = login_cookie(&app).await;
    for (request, expected) in [
        (
            Request::get("/api/v1/profiles/providers")
                .body(Body::empty())
                .unwrap(),
            serde_json::json!({"providers":{"codex-1":"OpenAI"}}),
        ),
        (
            Request::post("/api/v1/profiles/select")
                .header(CONTENT_TYPE, "application/json")
                .body(Body::from(
                    r#"{"provider":"OpenAI","profile_id":null,"target_template_id":null}"#,
                ))
                .unwrap(),
            serde_json::json!("codex-1"),
        ),
    ] {
        let (mut parts, body) = request.into_parts();
        parts.headers.insert(COOKIE, cookie.parse().unwrap());
        let response = app
            .clone()
            .oneshot(Request::from_parts(parts, body))
            .await
            .unwrap();
        assert_eq!(response.status(), StatusCode::OK);
        let body = json_body(response).await;
        if let Some(providers) = body.get("providers") {
            let providers: BTreeMap<String, mj_core::config::QuotaProvider> =
                serde_json::from_value(providers.clone()).unwrap();
            assert_eq!(
                providers.get("codex-1"),
                Some(&mj_core::config::QuotaProvider::OpenAI)
            );
        }
        assert_eq!(body, expected);
    }
}

#[tokio::test]
async fn one_session_is_readable_by_id_and_an_unknown_one_is_not_found() {
    let (app, _actions, _snapshot_tx, _bundles) = api_app(Arc::new(FakeBackend::default()), |_| {});

    let response = app
        .clone()
        .oneshot(
            bearer(Request::get("/api/v1/sessions/session-1"))
                .body(Body::empty())
                .unwrap(),
        )
        .await
        .unwrap();
    assert_eq!(response.status(), StatusCode::OK);
    assert_eq!(json_body(response).await["id"], "session-1");

    let response = app
        .oneshot(
            bearer(Request::get("/api/v1/sessions/session-9"))
                .body(Body::empty())
                .unwrap(),
        )
        .await
        .unwrap();
    assert_eq!(response.status(), StatusCode::NOT_FOUND);
}

/// A session that has been provisioned and whose worker has not attached
/// yet, which is what every session is for the seconds after it is created.
fn waiting_for_its_worker(snapshot: &mut ViewerSnapshot) {
    let session = &mut snapshot.sessions[0];
    session.state = "disconnected".into();
    session.lifecycle = ViewerLifecycleCategory::Live;
    session.has_error = false;
    session.capabilities.prompt = false;
}

fn lifecycle_owns_session(
    snapshot: &mut ViewerSnapshot,
    kind: ViewerOperationKind,
    state: mj_core::state::SessionState,
) {
    let session = &mut snapshot.sessions[0];
    session.state = state.as_str().into();
    session.lifecycle = ViewerLifecycleCategory::of(state);
    session.has_error = false;
    session.transitioning = kind.transition_kind().is_some();
    session.capabilities.prompt = false;
    session.operation = Some(Box::new(ViewerOperation {
        id: "lifecycle-1".into(),
        session_id: session.id.clone(),
        kind,
        started_at_epoch_seconds: 0,
        stages: Vec::new(),
        notice: None,
        cancellable: true,
    }));
}

// Hard-won: #1468: HTTP prompts were refused while lifecycle work owned the session.
#[tokio::test(start_paused = true)]
async fn prompts_and_user_messages_wait_for_lifecycle_work_to_finish() {
    use mj_core::state::SessionState;

    for (kind, state) in [
        (ViewerOperationKind::Move, SessionState::Running),
        (ViewerOperationKind::Resume, SessionState::Stopped),
        (ViewerOperationKind::Create, SessionState::Provisioning),
        (ViewerOperationKind::Checkpoint, SessionState::Checkpointing),
    ] {
        for endpoint in ["prompt", "message"] {
            let backend = Arc::new(FakeBackend {
                live_view: Some(live_view("flash", &["high"])),
                ..Default::default()
            });
            let (app, _actions, snapshots, _bundles) = api_app(backend.clone(), |snapshot| {
                lifecycle_owns_session(snapshot, kind, state);
            });
            let mut body = serde_json::json!({"text": "keep this input"});
            body[if endpoint == "prompt" {
                "command_id"
            } else {
                "request_id"
            }] = "lifecycle-prompt".into();
            let mut response = Box::pin(
                app.oneshot(
                    bearer(Request::post(format!(
                        "/api/v1/sessions/session-1/{endpoint}"
                    )))
                    .header(CONTENT_TYPE, "application/json")
                    .body(Body::from(body.to_string()))
                    .unwrap(),
                ),
            );
            assert!(
                tokio::time::timeout(std::time::Duration::from_secs(1), &mut response)
                    .await
                    .is_err(),
                "{endpoint} must wait for {kind:?} even when its record says {state:?}"
            );
            assert!(backend.submissions.lock().unwrap().is_empty());

            // Restoring a session can leave it temporarily stopped or failed.
            // The operation still owns the result until it finishes.
            snapshots.send_modify(|snapshot| {
                let session = &mut snapshot.sessions[0];
                session.state = "error".into();
                session.lifecycle = ViewerLifecycleCategory::Failed;
                session.has_error = true;
            });
            assert!(
                tokio::time::timeout(std::time::Duration::from_secs(1), &mut response)
                    .await
                    .is_err()
            );

            // The operation can finish before the worker's first report.
            snapshots.send_modify(|snapshot| {
                let session = &mut snapshot.sessions[0];
                session.operation = None;
                session.transitioning = false;
                session.state = "running".into();
                session.lifecycle = ViewerLifecycleCategory::Live;
                session.has_error = false;
            });
            assert!(
                tokio::time::timeout(std::time::Duration::from_secs(1), &mut response)
                    .await
                    .is_err()
            );
            snapshots.send_modify(|snapshot| snapshot.sessions[0].capabilities.prompt = true);
            let response = response.await.unwrap();
            assert_eq!(response.status(), StatusCode::ACCEPTED);
            assert_eq!(json_body(response).await["turn_id"], 1);
            assert_eq!(
                *backend.submissions.lock().unwrap(),
                vec![(
                    "lifecycle-prompt".into(),
                    mj_core::relay::RelayCommand::Prompt {
                        prompt: vec![agent_client_protocol::v1::schema::ContentBlock::Text(
                            agent_client_protocol::v1::schema::TextContent::new("keep this input"),
                        )],
                    },
                )]
            );
        }
    }
}

#[tokio::test]
async fn public_prompt_returns_the_worker_queue_refusal_as_conflict() {
    let message = "The session queue is full. Wait for queued prompts to run or remove queued input, then try again.";
    let backend = Arc::new(FakeBackend {
        prompt_refusal: Some(mj_core::refusal::Refusal::precondition(message)),
        ..Default::default()
    });
    let (app, _, _, _) = api_app(backend, |snapshot| {
        snapshot.sessions[0].capabilities.prompt = true;
    });
    let response = app
        .oneshot(
            bearer(Request::post("/api/v1/sessions/session-1/prompt"))
                .header(CONTENT_TYPE, "application/json")
                .body(Body::from(r#"{"text":"do the work"}"#))
                .unwrap(),
        )
        .await
        .unwrap();
    assert_eq!(response.status(), StatusCode::CONFLICT);
    let bytes = response.into_body().collect().await.unwrap().to_bytes();
    let error: serde_json::Value = serde_json::from_slice(&bytes).unwrap();
    assert_eq!(error["error"], message);
}

#[tokio::test(start_paused = true)]
async fn a_prompt_waiting_for_lifecycle_work_reports_its_terminal_result() {
    use mj_core::state::SessionState;

    for (kind, final_state, expected_status) in [
        (
            ViewerOperationKind::Suspend,
            Some(SessionState::Stopped),
            StatusCode::CONFLICT,
        ),
        (
            ViewerOperationKind::Resume,
            Some(SessionState::Error),
            StatusCode::CONFLICT,
        ),
        (ViewerOperationKind::Destroy, None, StatusCode::NOT_FOUND),
    ] {
        let backend = Arc::new(FakeBackend::default());
        let (app, _actions, snapshots, _bundles) = api_app(backend.clone(), |snapshot| {
            lifecycle_owns_session(snapshot, kind, SessionState::Running);
        });
        let mut response = Box::pin(
            app.oneshot(
                bearer(Request::post("/api/v1/sessions/session-1/prompt"))
                    .header(CONTENT_TYPE, "application/json")
                    .body(Body::from(r#"{"text":"keep this input"}"#))
                    .unwrap(),
            ),
        );
        assert!(
            tokio::time::timeout(std::time::Duration::from_secs(1), &mut response)
                .await
                .is_err()
        );
        snapshots.send_modify(|snapshot| {
            if let Some(state) = final_state {
                let session = &mut snapshot.sessions[0];
                session.operation = None;
                session.transitioning = false;
                session.state = state.as_str().into();
                session.lifecycle = ViewerLifecycleCategory::of(state);
                session.has_error = state == SessionState::Error;
            } else {
                snapshot.sessions = Default::default();
            }
        });
        assert_eq!(response.await.unwrap().status(), expected_status);
        assert!(backend.prompts.lock().unwrap().is_empty());
    }
}

#[tokio::test(start_paused = true)]
async fn a_prompt_waiting_on_a_transition_keeps_the_existing_readiness_deadline() {
    let backend = Arc::new(FakeBackend::default());
    let (app, _actions, _snapshots, _bundles) = api_app(backend.clone(), |snapshot| {
        lifecycle_owns_session(
            snapshot,
            ViewerOperationKind::Move,
            mj_core::state::SessionState::Running,
        );
        // A transition can be published before the operation is registered.
        snapshot.sessions[0].operation = None;
    });
    let mut response = Box::pin(
        app.oneshot(
            bearer(Request::post("/api/v1/sessions/session-1/prompt"))
                .header(CONTENT_TYPE, "application/json")
                .body(Body::from(r#"{"text":"keep this input"}"#))
                .unwrap(),
        ),
    );
    assert!(
        tokio::time::timeout(std::time::Duration::from_secs(59), &mut response)
            .await
            .is_err()
    );
    let response = tokio::time::timeout(std::time::Duration::from_secs(2), response)
        .await
        .expect("the existing readiness deadline still bounds the request")
        .unwrap();
    assert_eq!(response.status(), StatusCode::CONFLICT);
    assert!(json_body(response).await.to_string().contains("60 seconds"));
    assert!(backend.prompts.lock().unwrap().is_empty());
}

// Hard-won: a583fa10: new sessions returned prompt conflicts until their worker attached.
#[tokio::test]
async fn a_prompt_to_a_session_still_starting_is_taken_once_its_worker_attaches() {
    // F-4: a new session refused prompts with 409 for the twenty seconds its
    // worker took to attach, so every caller needed its own retry loop.
    let backend = Arc::new(FakeBackend {
        prompt_ordinal: 3,
        ..FakeBackend::default()
    });
    let (app, _actions, snapshot_tx, _bundles) = api_app(backend.clone(), waiting_for_its_worker);
    let request = mj_core::runtime::spawn(
        app.oneshot(
            bearer(Request::post("/api/v1/sessions/session-1/prompt"))
                .header(CONTENT_TYPE, "application/json")
                .body(Body::from(r#"{"text":"first words"}"#))
                .unwrap(),
        ),
    );
    tokio::time::sleep(std::time::Duration::from_millis(50)).await;
    // The handshake marks the record running a moment before the worker's
    // first report makes the session promptable.
    snapshot_tx.send_modify(|snapshot| snapshot.sessions[0].state = "running".into());
    tokio::time::sleep(std::time::Duration::from_millis(50)).await;
    assert!(
        !request.is_finished() && backend.prompts.lock().unwrap().is_empty(),
        "nothing is submitted or refused before the worker attaches"
    );

    snapshot_tx.send_modify(|snapshot| snapshot.sessions[0].capabilities.prompt = true);
    let response = request.await.unwrap().unwrap();

    assert_eq!(response.status(), StatusCode::ACCEPTED);
    assert_eq!(json_body(response).await["turn_id"], 3);
}

#[tokio::test]
async fn public_interrupt_submits_only_when_the_session_offers_it() {
    let (app, mut actions, snapshot_tx, _) =
        api_app(Arc::new(FakeBackend::default()), |snapshot| {
            // The daemon can publish an interrupt for queued recovery with no active prompt.
            snapshot.sessions[0].capabilities.interrupt_turn = true;
        });
    let request = || {
        bearer(Request::post("/api/v1/sessions/session-1/interrupt-turn"))
            .body(Body::empty())
            .unwrap()
    };
    let response = mj_core::runtime::spawn(app.clone().oneshot(request()));
    let action = tokio::time::timeout(Duration::from_secs(5), actions.recv())
        .await
        .unwrap()
        .unwrap();
    assert_eq!(
        action.action,
        ControllerAction::InterruptTurn {
            session_id: "session-1".into()
        }
    );
    action
        .reply
        .send(super::super::ActionOutcome::accepted())
        .unwrap();
    assert_eq!(
        response.await.unwrap().unwrap().status(),
        StatusCode::ACCEPTED
    );

    snapshot_tx.send_modify(|snapshot| snapshot.sessions[0].capabilities.interrupt_turn = false);
    assert_eq!(
        app.oneshot(request()).await.unwrap().status(),
        StatusCode::CONFLICT
    );
    assert!(actions.try_recv().is_err());
}

// Hard-won: 5dafd135: a withdrawn startup prompt was still submitted after the worker attached.
// Hard-won: 09f2862aa: an interrupt during a ready session's history write could not withdraw its prompt
#[tokio::test]
async fn an_interrupt_during_the_history_write_withdraws_a_ready_sessions_prompt() {
    let started = Arc::new(tokio::sync::Notify::new());
    let release = Arc::new(tokio::sync::Notify::new());
    let backend = Arc::new(FakeBackend {
        prompt_ordinal: 3,
        record_gate: Some((started.clone(), release.clone())),
        ..FakeBackend::default()
    });
    let (app, _actions, _snapshot_tx, _bundles) = api_app(backend.clone(), |snapshot| {
        snapshot.sessions[0].capabilities.prompt = true;
        snapshot.sessions[0].capabilities.interrupt_turn = false;
    });
    let prompt = mj_core::runtime::spawn(
        app.clone().oneshot(
            bearer(Request::post("/api/v1/sessions/session-1/prompt"))
                .header(CONTENT_TYPE, "application/json")
                .body(Body::from(r#"{"text":"stop me"}"#))
                .unwrap(),
        ),
    );
    tokio::time::timeout(std::time::Duration::from_secs(5), started.notified())
        .await
        .expect("the history write began");

    let interrupted = tokio::time::timeout(
        std::time::Duration::from_secs(5),
        app.oneshot(
            bearer(Request::post("/api/v1/sessions/session-1/interrupt-turn"))
                .body(Body::empty())
                .unwrap(),
        ),
    )
    .await
    .expect("the interrupt found the prompt to withdraw")
    .unwrap();
    assert_eq!(interrupted.status(), StatusCode::ACCEPTED);
    release.notify_one();

    let response = tokio::time::timeout(std::time::Duration::from_secs(5), prompt)
        .await
        .expect("the withdrawn prompt answers")
        .unwrap()
        .unwrap();
    assert_eq!(response.status(), StatusCode::CONFLICT);
    assert!(
        backend.prompts.lock().unwrap().is_empty(),
        "a withdrawn prompt is never submitted"
    );
}

#[tokio::test]
async fn an_interrupt_on_either_listener_withdraws_the_other_listeners_prompt() {
    let started = Arc::new(tokio::sync::Notify::new());
    let release = Arc::new(tokio::sync::Notify::new());
    let backend = Arc::new(FakeBackend {
        record_gate: Some((started.clone(), release.clone())),
        ..FakeBackend::default()
    });
    let (options, _actions, _snapshot_tx, _bundles, _client_state) = api_options_with_client_state(
        backend.clone(),
        |snapshot| {
            snapshot.sessions[0].capabilities.prompt = true;
            snapshot.sessions[0].capabilities.interrupt_turn = false;
        },
        absent_preferences_path(),
        None,
    );
    let loopback = router(options.clone());
    let phone = router(options);
    for (sender, interrupter) in [(&loopback, &phone), (&phone, &loopback)] {
        let prompt = sender.clone().oneshot(
            bearer(Request::post("/api/v1/sessions/session-1/prompt"))
                .header(CONTENT_TYPE, "application/json")
                .body(Body::from(r#"{"text":"stop me"}"#))
                .unwrap(),
        );
        tokio::pin!(prompt);
        tokio::select! {
            () = started.notified() => {}
            result = &mut prompt => panic!("prompt finished before it was held: {result:?}"),
        }
        let interrupt = interrupter
            .clone()
            .oneshot(
                bearer(Request::post("/api/v1/sessions/session-1/interrupt-turn"))
                    .body(Body::empty())
                    .unwrap(),
            )
            .await
            .unwrap();
        assert_eq!(interrupt.status(), StatusCode::ACCEPTED);
        release.notify_one();
        assert_eq!(prompt.await.unwrap().status(), StatusCode::CONFLICT);
    }
    assert!(backend.prompts.lock().unwrap().is_empty());
}

#[tokio::test(start_paused = true)]
async fn an_interrupt_withdraws_a_prompt_held_until_its_session_is_ready() {
    for lifecycle_busy in [false, true] {
        // R2-1: an ACP cancel sent while the prompt was held reached
        // interrupt-turn, which refused it because there was no turn yet. The
        // held prompt then became a turn that ran to completion.
        let backend = Arc::new(FakeBackend {
            prompt_ordinal: 3,
            ..FakeBackend::default()
        });
        let (app, _actions, snapshot_tx, _bundles) = api_app(backend.clone(), |snapshot| {
            if lifecycle_busy {
                lifecycle_owns_session(
                    snapshot,
                    ViewerOperationKind::Move,
                    mj_core::state::SessionState::Running,
                );
            } else {
                waiting_for_its_worker(snapshot);
            }
        });
        let held = mj_core::runtime::spawn(
            app.clone().oneshot(
                bearer(Request::post("/api/v1/sessions/session-1/prompt"))
                    .header(CONTENT_TYPE, "application/json")
                    .body(Body::from(r#"{"text":"first words"}"#))
                    .unwrap(),
            ),
        );
        tokio::time::sleep(std::time::Duration::from_millis(50)).await;

        let interrupted = app
            .oneshot(
                bearer(Request::post("/api/v1/sessions/session-1/interrupt-turn"))
                    .body(Body::empty())
                    .unwrap(),
            )
            .await
            .unwrap();
        assert_eq!(
            interrupted.status(),
            StatusCode::ACCEPTED,
            "interrupting a session withdraws the prompt it cannot take yet"
        );
        let response = tokio::time::timeout(std::time::Duration::from_secs(5), held)
            .await
            .expect("the held prompt answers once it is withdrawn")
            .unwrap()
            .unwrap();
        assert_eq!(response.status(), StatusCode::CONFLICT);
        let body = json_body(response).await;
        assert!(
            body.to_string().contains("interrupted"),
            "the refusal says why: {body}"
        );

        // The session coming up later must not revive the withdrawn prompt.
        snapshot_tx.send_modify(|snapshot| snapshot.sessions[0].capabilities.prompt = true);
        tokio::time::sleep(std::time::Duration::from_millis(50)).await;
        assert!(backend.prompts.lock().unwrap().is_empty());
    }
}

/// Launch finding R5-8: a prompt to a session in the `error` state was
/// refused with "this session cannot take a prompt right now", which reads
/// as "try again". It now says the session failed, why, and the two ways
/// out.
// Hard-won: 109d508d: failed sessions told prompt callers to try again without a remedy.
#[tokio::test]
async fn a_prompt_to_a_failed_session_says_it_failed_and_how_to_go_on() {
    let backend = Arc::new(FakeBackend::default());
    let (app, _actions, _snapshot_tx, _bundles) = api_app(backend.clone(), |snapshot| {
        let session = &mut snapshot.sessions[0];
        session.state = "error".into();
        session.lifecycle = ViewerLifecycleCategory::Failed;
        session.has_error = true;
        session.launch_error = Some("worker bootstrap failed: operation cancelled".into());
        // A checkpoint from an earlier suspension is what makes resume a
        // way out (launch finding R6-1).
        session.has_checkpoint = true;
        session.capabilities.prompt = false;
        session.capabilities.resume = true;
        session.capabilities.destroy = true;
    });
    let response = app
        .oneshot(
            bearer(Request::post("/api/v1/sessions/session-1/prompt"))
                .header(CONTENT_TYPE, "application/json")
                .body(Body::from(r#"{"text":"are you there"}"#))
                .unwrap(),
        )
        .await
        .unwrap();

    assert_eq!(response.status(), StatusCode::CONFLICT);
    let body = json_body(response).await.to_string();
    assert!(!body.contains("right now"), "{body}");
    assert!(body.contains("this session failed"), "{body}");
    assert!(
        body.contains("worker bootstrap failed: operation cancelled"),
        "{body}"
    );
    assert!(body.contains("mj resume --session session-1"), "{body}");
    assert!(body.contains("mj destroy --session session-1"), "{body}");
    assert!(backend.prompts.lock().unwrap().is_empty());
}

/// Launch finding R6-1: a launch that failed before it saved a checkpoint was
/// refused with advice to `mj resume` it, and that resume then failed in the
/// background with "session has no checkpoint". The refusal names only what
/// can work: destroying the session.
// Hard-won: 78245c3a: resume advice accepted a session with no checkpoint and then failed silently.
#[tokio::test]
async fn a_prompt_to_a_session_that_failed_before_its_first_checkpoint_offers_only_destroy() {
    let backend = Arc::new(FakeBackend::default());
    let (app, _actions, _snapshot_tx, _bundles) = api_app(backend.clone(), |snapshot| {
        // The fixture record has no checkpoint, like a launch that failed
        // before its first one. The capabilities are what the phone
        // projection publishes for a failed session with no operation.
        let session = &mut snapshot.sessions[0];
        session.state = "error".into();
        session.lifecycle = ViewerLifecycleCategory::Failed;
        session.has_error = true;
        session.launch_error = Some("worker bootstrap failed: operation cancelled".into());
        session.capabilities.prompt = false;
        session.capabilities.resume = true;
        session.capabilities.destroy = true;
    });
    let response = app
        .oneshot(
            bearer(Request::post("/api/v1/sessions/session-1/prompt"))
                .header(CONTENT_TYPE, "application/json")
                .body(Body::from(r#"{"text":"are you there"}"#))
                .unwrap(),
        )
        .await
        .unwrap();

    assert_eq!(response.status(), StatusCode::CONFLICT);
    let body = json_body(response).await.to_string();
    assert!(!body.contains("mj resume"), "{body}");
    assert!(body.contains("before it saved a checkpoint"), "{body}");
    assert!(body.contains("mj destroy --session session-1"), "{body}");
    assert!(
        body.contains("worker bootstrap failed: operation cancelled"),
        "{body}"
    );
    assert!(backend.prompts.lock().unwrap().is_empty());
}

fn start_body(extra: &str) -> String {
    format!(r#"{{"profile_id":"codex-1","target_id":"podman","bundle_id":"hel"{extra}}}"#)
}

fn start_request(body: String) -> Request<Body> {
    bearer(Request::post("/api/v1/sessions"))
        .header(CONTENT_TYPE, "application/json")
        .body(Body::from(body))
        .unwrap()
}

fn model_candidate(profile_id: &str, remaining_percent: u8, model: &str) -> SubagentCandidate {
    model_candidate_with_efforts(profile_id, remaining_percent, model, &["high"])
}

fn model_candidate_for_harness(
    profile_id: &str,
    remaining_percent: u8,
    model: &str,
    harness: mj_core::config::HarnessKind,
) -> SubagentCandidate {
    let mut candidate = model_candidate(profile_id, remaining_percent, model);
    candidate.harness = harness;
    candidate
}

fn model_candidate_with_efforts(
    profile_id: &str,
    remaining_percent: u8,
    model: &str,
    effort_values: &[&str],
) -> SubagentCandidate {
    SubagentCandidate {
        profile_id: profile_id.into(),
        harness: mj_core::config::HarnessKind::Codex,
        may_consume_credits: false,
        choices: mj_core::worker_launch::ProfileConfig {
            model: Some(model.into()),
            models: vec![mj_core::acp::SessionConfigChoice {
                value: model.into(),
                name: model.into(),
                description: None,
            }],
            efforts: effort_values
                .iter()
                .map(|effort| mj_core::acp::SessionConfigChoice {
                    value: (*effort).into(),
                    name: (*effort).into(),
                    description: None,
                })
                .collect(),
            observed_at: 1,
        },
        quota: crate::server::api::CandidateQuota::Subscription {
            monthly_price_usd: None,
            refreshed_at_epoch_seconds: 0,
            paid_credits: None,
            windows: vec![mj_accounts::quota::QuotaWindow {
                label: "Week".into(),
                remaining_percent: Some(remaining_percent),
                duration_seconds: None,
                model_scope: None,
                used: None,
                limit: None,
                resets: None,
                resets_at_epoch_seconds: None,
            }],
        },
        unhealthy: Default::default(),
        cache_identity: None,
    }
}

#[tokio::test]
async fn bare_session_start_with_primary_forwards_model_and_effort_to_followup() {
    let directory = tempfile::tempdir().unwrap();
    let preferences_path = directory.path().join("go.json");
    let backend = Arc::new(FakeBackend {
        subagent_configuration: Some(mj_core::config::SubagentConfig {
            primary: vec![mj_core::config::SubagentChoice {
                model: "gpt-6.1-sol".into(),
                effort: Some("xhigh".into()),
            }],
            ..Default::default()
        }),
        session_model_candidates: Some(SubagentCandidates {
            offered: vec![model_candidate_with_efforts(
                "codex-1",
                80,
                "gpt-6.1-sol",
                &["high", "xhigh"],
            )],
            unavailable: Vec::new(),
        }),
        ..FakeBackend::default()
    });
    let (app, mut actions, _, _) = api_app_with_preferences(
        backend.clone(),
        |snapshot| snapshot.primary_configured = true,
        preferences_path,
    );
    let response = mj_core::runtime::spawn(app.oneshot(start_request(
        r#"{"bundle_id":"hel","target_id":"podman"}"#.into(),
    )));
    let request = actions.recv().await.unwrap();
    assert!(matches!(
        request.action,
        ControllerAction::New { ref profile_id, .. } if profile_id == "codex-1"
    ));
    request
        .reply
        .send(ActionOutcome::Accepted {
            session_id: Some("sess-primary-1".into()),
            notice: None,
        })
        .unwrap();
    let response = response.await.unwrap().unwrap();
    assert_eq!(response.status(), StatusCode::CREATED);
    let followups = backend.followups.lock().unwrap();
    assert_eq!(followups.len(), 1);
    assert_eq!(followups[0].1.model.as_deref(), Some("gpt-6.1-sol"));
    assert_eq!(followups[0].1.effort.as_deref(), Some("xhigh"));
}

#[tokio::test]
async fn model_first_session_start_selects_the_profile_that_offers_the_model() {
    let directory = tempfile::tempdir().unwrap();
    let preferences_path = directory.path().join("go.json");
    save_global_default(&preferences_path, "codex-1", "podman");
    let backend = Arc::new(FakeBackend {
        session_model_candidates: Some(SubagentCandidates {
            offered: vec![
                model_candidate_with_efforts("codex-1", 80, "gpt-6.6", &[]),
                model_candidate_for_harness(
                    "grok-main",
                    80,
                    "grok-4.6",
                    mj_core::config::HarnessKind::Grok,
                ),
            ],
            unavailable: Vec::new(),
        }),
        ..FakeBackend::default()
    });
    let (app, mut actions, _, _) = api_app_with_preferences(
        backend.clone(),
        |snapshot| {
            snapshot.profiles.push(ViewerProfile {
                availability: Default::default(),
                id: "grok-main".into(),

                capabilities_key: String::new(),

                harness_kind: "grok".into(),

                quota_pools: Vec::new(),
                quota: None,
            });
        },
        preferences_path,
    );
    let response = mj_core::runtime::spawn(app.oneshot(start_request(
        r#"{"bundle_id":"hel","model":"grok-4.6","effort":"high"}"#.into(),
    )));

    let request = actions.recv().await.unwrap();
    assert!(matches!(
        request.action,
        ControllerAction::New { ref profile_id, .. } if profile_id == "grok-main"
    ));
    request
        .reply
        .send(ActionOutcome::Accepted {
            session_id: Some("session-2".into()),
            notice: None,
        })
        .unwrap();
    let response = response.await.unwrap().unwrap();
    assert_eq!(response.status(), StatusCode::CREATED);
    let followups = backend.followups.lock().unwrap();
    assert_eq!(followups.len(), 1);
    assert_eq!(followups[0].0, "session-2");
    assert_eq!(followups[0].1.model.as_deref(), Some("grok-4.6"));
    assert_eq!(followups[0].1.effort.as_deref(), Some("high"));
}

// Hard-won: 0bb46ff94: the create API checked the enabled-only snapshot, so `mj new --profile <disabled>` was refused.
#[tokio::test]
async fn session_start_accepts_a_named_disabled_profile_but_not_a_disabled_saved_default() {
    let directory = tempfile::tempdir().unwrap();
    let preferences_path = directory.path().join("go.json");
    save_global_default(&preferences_path, "gemini", "podman");
    let (app, mut actions, _, _) = api_app_with_preferences(
        Arc::new(FakeBackend::default()),
        |snapshot| {
            snapshot.disabled_profile_ids.insert("gemini".into());
        },
        preferences_path,
    );

    let response = app
        .clone()
        .oneshot(start_request(r#"{"bundle_id":"hel"}"#.into()))
        .await
        .unwrap();
    assert_eq!(response.status(), StatusCode::BAD_REQUEST);
    let body = json_body(response).await;
    assert!(
        body.to_string()
            .contains(r#"the saved default names an unknown profile \"gemini\""#),
        "{body}"
    );

    let response = mj_core::runtime::spawn(app.oneshot(start_request(
        r#"{"profile_id":"gemini","target_id":"podman","bundle_id":"hel"}"#.into(),
    )));
    let request = actions.recv().await.unwrap();
    assert!(matches!(
        request.action,
        ControllerAction::New { ref profile_id, .. } if profile_id == "gemini"
    ));
    request
        .reply
        .send(ActionOutcome::Accepted {
            session_id: Some("session-2".into()),
            notice: None,
        })
        .unwrap();
    assert_eq!(
        response.await.unwrap().unwrap().status(),
        StatusCode::CREATED
    );
}

#[tokio::test]
async fn model_first_session_start_reports_incompatible_profiles_in_the_api_error() {
    let directory = tempfile::tempdir().unwrap();
    let preferences_path = directory.path().join("go.json");
    save_global_default(&preferences_path, "codex-1", "podman");
    let backend = Arc::new(FakeBackend {
        session_model_candidates: Some(SubagentCandidates {
            offered: vec![model_candidate_with_efforts("codex-1", 80, "gpt-6.6", &[])],
            unavailable: vec![("claude-2".into(), "authentication expired".into())],
        }),
        ..FakeBackend::default()
    });
    let (app, mut actions, _, _) = api_app_with_preferences(backend, |_| {}, preferences_path);

    let response = app
        .oneshot(start_request(
            r#"{"bundle_id":"hel","model":"grok-4.6"}"#.into(),
        ))
        .await
        .unwrap();
    let status = response.status();
    let body = json_body(response).await;
    let rendered = format!(
        "HTTP {}\n{}\n",
        status.as_u16(),
        serde_json::to_string_pretty(&body).unwrap()
    );
    mj_core::golden::assert_golden(
        env!("CARGO_MANIFEST_DIR"),
        "start-model-incompatible-profile",
        &rendered,
    );
    assert_eq!(status, StatusCode::BAD_REQUEST);
    assert!(
        actions.try_recv().is_err(),
        "an incompatible model is refused before session creation"
    );
}

#[tokio::test]
async fn start_without_later_history_needs_at_and_reaches_the_controller() {
    let backend = Arc::new(FakeBackend::default());
    let (app, mut actions, _snapshot_tx, _bundles) = api_app(backend, |_| {});

    let response = app
        .clone()
        .oneshot(start_request(start_body(r#","no_later_history":true"#)))
        .await
        .unwrap();
    assert_eq!(response.status(), StatusCode::BAD_REQUEST);
    assert!(
        json_body(response)
            .await
            .to_string()
            .contains("requires `at`"),
        "the refusal names the missing field"
    );
    assert!(actions.try_recv().is_err());

    let at = "0123456789abcdef0123456789abcdef01234567";
    let base = "89abcdef0123456789abcdef0123456789abcdef";
    let _response = mj_core::runtime::spawn(app.oneshot(start_request(start_body(&format!(
        r#","at":"{at}","base":"{base}","no_later_history":true"#
    )))));
    let request = actions.recv().await.unwrap();
    let ControllerAction::New {
        at: requested_at,
        base: requested_base,
        no_later_history,
        ..
    } = &request.action
    else {
        panic!("expected a new session action");
    };
    assert_eq!(requested_at.as_deref(), Some(at));
    assert_eq!(requested_base.as_deref(), Some(base));
    assert!(*no_later_history);
}

// Hard-won: d91504f8: API-created container sessions had no CPU or memory limits.
#[tokio::test]
async fn start_returns_the_created_session_and_hands_its_prompt_to_the_followup() {
    let backend = Arc::new(FakeBackend::default());
    let (app, mut actions, _snapshot_tx, _bundles) = api_app(backend.clone(), |_| {});

    let old_name = app
        .clone()
        .oneshot(start_request(start_body(r#","no_mailbox":true"#)))
        .await
        .unwrap();
    assert_eq!(old_name.status(), StatusCode::UNPROCESSABLE_ENTITY);
    assert!(actions.try_recv().is_err());

    let response = mj_core::runtime::spawn(app.oneshot(start_request(start_body(
        r#","prompt":"add a README line","no_github_events":true,"no_github_credentials":true,"remember_container_size":true"#,
    ))));
    let request = actions.recv().await.unwrap();
    assert_eq!(
        request.action,
        ControllerAction::New {
            oracle: None,
            oracle_choice: None,
            remember_launch_choices: false,
            remember_container_size: true,
            review: None,
            no_project_memory: false,
            no_github_events: true,
            no_github_credentials: true,
            notifications_ignored: false,
            at: None,
            branch: None,
            base: None,
            no_later_history: false,
            subagents: None,
            create_managed_worktree: None,
            workspace_id: FakeWorkspaces::record("existing").id,
            profile_id: "codex-1".into(),
            bundle_id: "hel".into(),
            target_id: "podman".into(),
            // A container session is never created without a limit.
            resource_allocation: Some(Box::new(SessionResourceAllocation::Container {
                cpus: mj_core::state::BASELINE_CONTAINER_CPUS,
                memory_bytes: mj_core::state::BASELINE_CONTAINER_MEMORY_BYTES,
            })),
            title: None,
            project_directory: None,
            additional_mounts: Vec::new(),
            dirty_ack: Vec::new(),
        }
    );
    request
        .reply
        .send(ActionOutcome::Accepted {
            session_id: Some("session-2".into()),
            notice: None,
        })
        .unwrap();

    let response = response.await.unwrap().unwrap();
    assert_eq!(response.status(), StatusCode::CREATED);
    assert_eq!(json_body(response).await["session_id"], "session-2");
    let followups = backend.followups.lock().unwrap();
    assert_eq!(followups.len(), 1);
    assert_eq!(followups[0].0, "session-2");
    assert_eq!(
        followups[0].1.prompt.as_deref(),
        Some("add a README line"),
        "the first prompt is the backend's to submit once the harness is ready"
    );
}

// Hard-won: e47f4581: session creation ignored configured profiles outside the sub-agent pool.
#[tokio::test]
async fn start_without_a_profile_selects_from_all_configured_profiles_by_quota() {
    let directory = tempfile::tempdir().unwrap();
    let preferences = directory.path().join("go.json");
    save_global_default(&preferences, "codex-1", "podman");
    let eligible_candidates = SubagentCandidates {
        offered: vec![
            model_candidate("codex-1", 0, "luna"),
            model_candidate_with_efforts("quota-wrong-effort", 99, "luna", &["low"]),
            model_candidate("quota-winner", 0, "luna"),
        ],
        unavailable: Vec::new(),
    };
    let mut session_candidates = eligible_candidates.clone();
    session_candidates.offered.push(model_candidate_for_harness(
        "claude4",
        98,
        "luna",
        mj_core::config::HarnessKind::Claude,
    ));
    let backend = Arc::new(FakeBackend {
        session_model_candidates: Some(session_candidates),
        subagent_model_candidates: Some(eligible_candidates),
        ..FakeBackend::default()
    });
    let expected = "claude4";
    let (app, mut actions, _, _) = api_app_with_preferences(
        backend.clone(),
        |snapshot| {
            snapshot.profiles.push(crate::server::ViewerProfile {
                availability: Default::default(),
                id: "quota-winner".into(),
                harness_kind: "codex".into(),

                capabilities_key: String::new(),

                quota_pools: Vec::new(),
                quota: None,
            });
            snapshot.profiles.push(crate::server::ViewerProfile {
                availability: Default::default(),
                id: "claude4".into(),
                harness_kind: "claude".into(),

                capabilities_key: String::new(),

                quota_pools: Vec::new(),
                quota: None,
            });
        },
        preferences,
    );

    let response = mj_core::runtime::spawn(app.oneshot(start_request(
        r#"{"bundle_id":"hel","model":"luna","effort":"high","prompt":"go"}"#.into(),
    )));
    let request = actions.recv().await.unwrap();
    let ControllerAction::New { profile_id, .. } = &request.action else {
        panic!("expected a New action, got {:?}", request.action);
    };
    assert_eq!(profile_id, expected);
    request
        .reply
        .send(ActionOutcome::Accepted {
            session_id: Some("session-2".into()),
            notice: None,
        })
        .unwrap();
    assert_eq!(
        response.await.unwrap().unwrap().status(),
        StatusCode::CREATED
    );
    let followups = backend.followups.lock().unwrap();
    assert_eq!(followups[0].1.model.as_deref(), Some("luna"));
    assert_eq!(followups[0].1.effort.as_deref(), Some("high"));
    assert_eq!(followups[0].1.prompt.as_deref(), Some("go"));
}

// Hard-won: 4b84c75cf: weighted draws made the valid Codex winner nondeterministic.
#[tokio::test]
async fn subagent_model_selection_uses_any_enabled_profile() {
    let backend: Arc<dyn SubagentBackend> = Arc::new(FakeBackend {
        subagent_configuration: Some(mj_core::config::SubagentConfig {
            straightforward: vec![mj_core::config::SubagentChoice {
                model: "luna".into(),
                effort: None,
            }],
            subtle: vec![mj_core::config::SubagentChoice {
                model: "luna".into(),
                effort: None,
            }],
            ..Default::default()
        }),
        session_model_candidates: Some(SubagentCandidates {
            offered: vec![
                model_candidate("codex-1", 5, "luna"),
                model_candidate_for_harness(
                    "claude4",
                    98,
                    "luna",
                    mj_core::config::HarnessKind::Claude,
                ),
            ],
            unavailable: Vec::new(),
        }),
        subagent_model_candidates: Some(SubagentCandidates {
            offered: vec![
                // Keep the cross-profile assertion independent of the weighted random draw.
                model_candidate("codex-1", 0, "luna"),
                model_candidate_for_harness(
                    "claude4",
                    98,
                    "luna",
                    mj_core::config::HarnessKind::Claude,
                ),
            ],
            unavailable: Vec::new(),
        }),
        ..FakeBackend::default()
    });

    let selection = crate::server::api::resolve_subagent_policy_selection(
        &backend,
        "codex-1",
        &mj_core::subagent::SubagentPolicy::Mjolnir {
            orchestrators: false,
            straightforward: None,
            subtle: None,
        },
        mj_core::subagent::SubagentTaskType::Straightforward,
    )
    .await
    .unwrap();

    assert_eq!(selection.profile_id, "claude4");
}

#[tokio::test]
async fn start_without_a_profile_load_balances_with_and_without_explicit_effort() {
    let directory = tempfile::tempdir().unwrap();
    let preferences = directory.path().join("go.json");
    save_global_default(&preferences, "codex-1", "podman");
    let backend = Arc::new(FakeBackend {
        session_model_candidates: Some(SubagentCandidates {
            offered: vec![
                model_candidate_for_harness(
                    "kimi-1",
                    80,
                    "luna",
                    mj_core::config::HarnessKind::Kimi,
                ),
                model_candidate("codex-1", 80, "luna"),
            ],
            unavailable: Vec::new(),
        }),
        ..FakeBackend::default()
    });
    let (app, mut actions, _, _) = api_app_with_preferences(
        backend,
        |snapshot| {
            snapshot.profiles.push(crate::server::ViewerProfile {
                availability: Default::default(),
                id: "kimi-1".into(),
                harness_kind: "kimi".into(),
                capabilities_key: String::new(),
                quota_pools: Vec::new(),
                quota: None,
            });
        },
        preferences,
    );

    for target in ["podman", "raw"] {
        for effort in [None, Some("high")] {
            let mut selected = std::collections::BTreeSet::new();
            // Exercise both session-selection paths through the public API. With
            // equal weights, missing either account in 64 draws has probability 2^-63.
            for _ in 0..64 {
                let mut body = serde_json::json!({
                    "bundle_id": "hel", "target_id": target, "model": "luna"
                });
                if target == "raw" {
                    body["project_directory"] = "/work/project".into();
                }
                if let Some(effort) = effort {
                    body["effort"] = effort.into();
                }
                let mut response =
                    mj_core::runtime::spawn(app.clone().oneshot(start_request(body.to_string())));
                let request = tokio::select! {
                    request = actions.recv() => request.unwrap(),
                    early = &mut response => {
                        let response = early.unwrap().unwrap();
                        panic!("start returned before its action: {} {}", response.status(), json_body(response).await);
                    },
                };
                let ControllerAction::New { profile_id, .. } = &request.action else {
                    panic!("expected a New action, got {:?}", request.action);
                };
                assert!(["codex-1", "kimi-1"].contains(&profile_id.as_str()));
                selected.insert(profile_id.clone());
                request
                    .reply
                    .send(ActionOutcome::Accepted {
                        session_id: Some("session-2".into()),
                        notice: None,
                    })
                    .unwrap();
                assert_eq!(
                    response.await.unwrap().unwrap().status(),
                    StatusCode::CREATED
                );
            }
            assert_eq!(
                selected.len(),
                2,
                "model-first launches must spread across accounts, even with a saved default"
            );
        }
    }
}

// Hard-won: #1534: model-first starts forwarded the request alias instead of the selected harness value.
#[tokio::test]
async fn model_first_sonnet_alias_uses_the_selected_profiles_launch_value() {
    let recorded: std::collections::BTreeMap<String, Vec<mj_core::acp::SessionConfigChoice>> =
        serde_json::from_str(include_str!(
            "../../../../mj-core/tests/fixtures/claude-antigravity-models.json"
        ))
        .unwrap();
    let mut rendered = String::new();
    for (claude_left, gemini_left) in [(0, 100), (100, 0)] {
        for effort in [None, Some("high")] {
            let mut claude = model_candidate_for_harness(
                "claude",
                claude_left,
                "sonnet",
                mj_core::config::HarnessKind::Claude,
            );
            claude.choices.models = recorded["claude"].clone();
            let mut gemini = model_candidate_for_harness(
                "gemini",
                gemini_left,
                "claude-sonnet-5-5",
                mj_core::config::HarnessKind::Antigravity,
            );
            gemini.choices.models = recorded["antigravity"].clone();
            if let CandidateQuota::Subscription { windows, .. } = &mut gemini.quota {
                windows[0].model_scope = Some("claude,gpt".into());
            }
            let backend = Arc::new(FakeBackend {
                session_model_candidates: Some(SubagentCandidates {
                    offered: vec![claude, gemini],
                    unavailable: vec![],
                }),
                ..Default::default()
            });
            let (app, mut actions, _, _) = api_app(backend.clone(), |snapshot| {
                for (id, kind) in [("claude", "claude"), ("gemini", "antigravity")] {
                    snapshot.profiles.push(crate::server::ViewerProfile {
                        availability: Default::default(),
                        id: id.into(),
                        harness_kind: kind.into(),
                        capabilities_key: String::new(),
                        quota_pools: Vec::new(),
                        quota: None,
                    });
                }
            });
            let mut body =
                serde_json::json!({"bundle_id":"hel", "target_id":"podman", "model":"sonnet"});
            if let Some(effort) = effort {
                body["effort"] = effort.into();
            }
            let mut response =
                mj_core::runtime::spawn(app.oneshot(start_request(body.to_string())));
            let request = tokio::select! {
                request = actions.recv() => request.unwrap(),
                early = &mut response => panic!("start failed before creating a session: {:?}", early.unwrap().unwrap().status()),
            };
            let ControllerAction::New { profile_id, .. } = &request.action else {
                panic!("expected New")
            };
            let profile = profile_id.clone();
            request
                .reply
                .send(ActionOutcome::Accepted {
                    session_id: Some("session-2".into()),
                    notice: None,
                })
                .unwrap();
            let response = response.await.unwrap().unwrap();
            let status = response.status();
            assert_eq!(status, StatusCode::CREATED);
            let response = json_body(response).await;
            let followups = backend.followups.lock().unwrap();
            let followup = &followups[0].1;
            rendered.push_str(&format!("quota Claude={claude_left}% Gemini-Claude={gemini_left}%, effort={}\nHTTP {}\n{}\nprofile={profile}, model={}, effort={}\n\n", effort.unwrap_or("default"), status.as_u16(), serde_json::to_string_pretty(&response).unwrap(), followup.model.as_deref().unwrap(), followup.effort.as_deref().unwrap_or("default")));
        }
    }
    mj_core::golden::assert_golden(
        env!("CARGO_MANIFEST_DIR"),
        "start-sonnet-model-identity",
        &rendered,
    );
}

#[tokio::test]
async fn start_without_a_saved_default_selects_a_model_with_an_explicit_target() {
    let backend = Arc::new(FakeBackend {
        session_model_candidates: Some(SubagentCandidates {
            offered: vec![
                model_candidate("zeta", 80, "luna"),
                model_candidate("alpha", 80, "luna"),
            ],
            unavailable: Vec::new(),
        }),
        ..FakeBackend::default()
    });
    let (app, mut actions, _, _) = api_app(backend, |snapshot| {
        for id in ["alpha", "zeta"] {
            snapshot.profiles.push(crate::server::ViewerProfile {
                availability: Default::default(),
                id: id.into(),
                harness_kind: "codex".into(),

                capabilities_key: String::new(),

                quota_pools: Vec::new(),
                quota: None,
            });
        }
    });

    let response = mj_core::runtime::spawn(app.oneshot(start_request(
        r#"{"bundle_id":"hel","target_id":"podman","model":"luna"}"#.into(),
    )));
    let request = actions.recv().await.unwrap();
    let ControllerAction::New {
        profile_id,
        target_id,
        ..
    } = &request.action
    else {
        panic!("expected a New action, got {:?}", request.action);
    };
    assert!(["alpha", "zeta"].contains(&profile_id.as_str()));
    assert_eq!(target_id, "podman");
    request
        .reply
        .send(ActionOutcome::Accepted {
            session_id: Some("session-2".into()),
            notice: None,
        })
        .unwrap();
    assert_eq!(
        response.await.unwrap().unwrap().status(),
        StatusCode::CREATED
    );
}

#[tokio::test]
async fn start_without_a_saved_target_requires_an_explicit_target() {
    let (app, mut actions, _, _) = api_app(Arc::new(FakeBackend::default()), |_| {});
    let response = app
        .oneshot(start_request(
            r#"{"bundle_id":"hel","model":"luna"}"#.into(),
        ))
        .await
        .unwrap();

    assert_eq!(response.status(), StatusCode::BAD_REQUEST);
    let message = json_body(response).await["error"]
        .as_str()
        .unwrap()
        .to_owned();
    assert!(message.contains("target_id"), "{message}");
    assert!(message.contains("no saved default"), "{message}");
    assert!(actions.try_recv().is_err());
}

// Hard-won: e47f4581: unavailable-model errors described session candidates as sub-agent eligible.
#[tokio::test]
async fn start_without_a_profile_reports_configured_profiles_for_an_unavailable_model() {
    let directory = tempfile::tempdir().unwrap();
    let preferences = directory.path().join("go.json");
    save_global_default(&preferences, "codex-1", "podman");
    let backend = Arc::new(FakeBackend {
        session_model_candidates: Some(SubagentCandidates {
            offered: vec![model_candidate("codex-1", 5, "luna")],
            unavailable: vec![("broken-login".into(), "login was rejected".into())],
        }),
        ..FakeBackend::default()
    });
    let (app, mut actions, _, _) = api_app_with_preferences(backend, |_| {}, preferences);

    let response = app
        .oneshot(start_request(
            r#"{"bundle_id":"hel","model":"missing"}"#.into(),
        ))
        .await
        .unwrap();
    assert_eq!(response.status(), StatusCode::BAD_REQUEST);
    let body = json_body(response).await["error"]
        .as_str()
        .unwrap()
        .to_owned();
    assert!(
        body.contains("no configured profile offers model \"missing\""),
        "{body}"
    );
    assert!(!body.contains("eligible"), "{body}");
    assert!(!body.contains("sub-agent"), "{body}");
    assert!(body.contains("broken-login (login was rejected)"), "{body}");
    assert!(actions.try_recv().is_err(), "nothing was launched");
}

// Hard-won: e47f4581: model-first effort refusals called configured profiles “eligible”.
#[tokio::test]
async fn start_without_a_profile_refuses_an_effort_the_selected_model_does_not_offer() {
    let directory = tempfile::tempdir().unwrap();
    let preferences = directory.path().join("go.json");
    save_global_default(&preferences, "codex-1", "podman");
    let backend = Arc::new(FakeBackend {
        session_model_candidates: Some(SubagentCandidates {
            offered: vec![model_candidate("codex-1", 80, "luna")],
            unavailable: Vec::new(),
        }),
        ..FakeBackend::default()
    });
    let (app, mut actions, _, _) = api_app_with_preferences(backend, |_| {}, preferences);

    let response = app
        .oneshot(start_request(
            r#"{"bundle_id":"hel","model":"luna","effort":"ultra"}"#.into(),
        ))
        .await
        .unwrap();
    assert_eq!(response.status(), StatusCode::BAD_REQUEST);
    let body = json_body(response).await["error"]
        .as_str()
        .unwrap()
        .to_owned();
    assert!(
        body.contains("no configured profile offers model \"luna\" with effort \"ultra\""),
        "{body}"
    );
    assert!(!body.contains("eligible"), "{body}");
    assert!(body.contains("codex-1 offers efforts: high"), "{body}");
    assert!(actions.try_recv().is_err(), "nothing was launched");
}
/// The unavailable-model refusal reaches the client with its code, so each
/// client can add the remedy that fits it.
// Hard-won: 9fe54d8e: API refusals directed browser callers to CLI-only flags.
#[tokio::test]
async fn start_answers_an_unavailable_subagent_model_with_a_code() {
    let backend = Arc::new(FakeBackend::default());
    let (app, mut actions, _snapshot_tx, _bundles) = api_app(backend, |_| {});
    let body = start_body(r#","subagents":{"mode":"single_model","model":"fake-model"}"#);
    let response = mj_core::runtime::spawn(app.oneshot(start_request(body)));
    let request = actions.recv().await.unwrap();
    request
        .reply
        .send(ActionOutcome::Refused(
            mj_core::refusal::Refusal::unusable(
                "Selected subagent model \"fake-model\" is unavailable.",
            )
            .with_code(mj_core::subagent::CHOICE_UNAVAILABLE_CODE),
        ))
        .unwrap();
    let response = response.await.unwrap().unwrap();
    assert_eq!(response.status(), StatusCode::UNPROCESSABLE_ENTITY);
    let error = json_body(response).await;
    assert_eq!(error["code"], mj_core::subagent::CHOICE_UNAVAILABLE_CODE);
    assert!(error["error"].as_str().unwrap().contains("fake-model"));
}

// Hard-won: d91504f8: API-created container sessions had no CPU or memory limits.
#[tokio::test]
async fn start_sizes_a_container_session_from_the_host_default_and_overrides() {
    let host = mj_core::state::HostContainerSize {
        cpus: 16,
        memory_bytes: 64 << 30,
    };
    let backend = Arc::new(FakeBackend::default());
    let (app, mut actions, _snapshot_tx, _bundles) = api_app(backend, |snapshot| {
        let target = snapshot
            .targets
            .iter_mut()
            .find(|target| target.id == "podman")
            .unwrap();
        target.container_host_limits = Some(host);
        target.default_resource_allocation = Some(SessionResourceAllocation::Container {
            cpus: 12,
            memory_bytes: 48 << 30,
        });
    });

    // One override keeps the default for the other dimension.
    let response = mj_core::runtime::spawn(
        app.clone()
            .oneshot(start_request(start_body(r#","cpus":4"#))),
    );
    let request = actions.recv().await.unwrap();
    let ControllerAction::New {
        resource_allocation,
        ..
    } = &request.action
    else {
        panic!("expected a New action, got {:?}", request.action);
    };
    assert_eq!(
        resource_allocation.as_deref(),
        Some(&SessionResourceAllocation::Container {
            cpus: 4,
            memory_bytes: 48 << 30,
        })
    );
    request
        .reply
        .send(ActionOutcome::Accepted {
            session_id: Some("session-2".into()),
            notice: None,
        })
        .unwrap();
    assert_eq!(
        response.await.unwrap().unwrap().status(),
        StatusCode::CREATED
    );

    // A size the host cannot give is refused before anything is created.
    let response = app
        .clone()
        .oneshot(start_request(start_body(&format!(
            r#","memory_bytes":{}"#,
            host.memory_bytes + 1
        ))))
        .await
        .unwrap();
    assert_eq!(response.status(), StatusCode::BAD_REQUEST);

    // A bare target has no container size to override.
    let response = app
        .oneshot(start_request(
            r#"{"profile_id":"codex-1","target_id":"raw","project_directory":"/repo","cpus":4}"#
                .into(),
        ))
        .await
        .unwrap();
    assert_eq!(response.status(), StatusCode::BAD_REQUEST);
    let body = json_body(response).await.to_string();
    assert!(body.contains("not a container target"), "{body}");
    assert!(
        actions.try_recv().is_err(),
        "no refused start reaches the controller"
    );
}

/// Launch finding R2-4: `mj workspaces create default` answered `500
/// Internal Server Error` with a sentence about sessions made before a
/// workspace was required. The name is the caller's mistake, so it is refused
/// as other unusable names are, in words a new user can act on.
// Hard-won: 26ae8304: a reserved workspace name returned 500 for caller error.
#[tokio::test]
async fn the_reserved_workspace_name_is_refused_as_the_callers_mistake() {
    let backend = Arc::new(FakeBackend {
        workspaces: FakeWorkspaces::empty(),
        ..FakeBackend::default()
    });
    let (app, _actions, _snapshot_tx, _bundles) = api_app(backend.clone(), |_| {});

    let response = app
        .oneshot(
            bearer(Request::post("/api/v1/workspaces"))
                .header(CONTENT_TYPE, "application/json")
                .body(Body::from(r#"{"name":" Default "}"#))
                .unwrap(),
        )
        .await
        .unwrap();
    assert_eq!(response.status(), StatusCode::BAD_REQUEST);
    let body = json_body(response).await.to_string();
    assert!(
        body.contains("the workspace name \\\"default\\\" is reserved"),
        "{body}"
    );
    // Launch finding R3-11: the refusal gave no reason. It says what the
    // name is kept for.
    assert!(
        body.contains("sessions made before Mjolnir had workspaces"),
        "{body}"
    );
    assert!(body.contains("choose another name"), "{body}");
    assert!(backend.workspaces.0.lock().unwrap().is_empty());
}

// Hard-won: 5bf8e5cf: a client key could resurrect a session after failed close.
#[tokio::test]
async fn start_rejects_a_request_that_still_sends_an_idempotency_key() {
    let backend = Arc::new(FakeBackend::default());
    let (app, mut actions, _snapshot_tx, _bundles) = api_app(backend.clone(), |_| {});

    let response = app
        .oneshot(start_request(start_body(r#","idempotency_key":"key-1""#)))
        .await
        .unwrap();
    assert_eq!(
        response.status(),
        StatusCode::UNPROCESSABLE_ENTITY,
        "the field is gone, so the body no longer parses"
    );
    let body = response.into_body().collect().await.unwrap().to_bytes();
    let body = String::from_utf8_lossy(&body);
    assert!(
        body.contains("idempotency_key"),
        "the refusal must name the field it did not expect: {body}"
    );
    assert!(
        actions.try_recv().is_err(),
        "a request that does not parse must not reach the controller"
    );
    assert!(backend.followups.lock().unwrap().is_empty());
}

// Hard-won: 0e7cbe7a: transcript API defaults silently omitted verbose roles.
#[tokio::test]
async fn the_transcript_clamps_its_limit_and_reads_items_as_text() {
    let backend = Arc::new(FakeBackend {
        transcript: Mutex::new(Some(TranscriptPage {
            next_after_seq: 9,
            items: vec![Arc::new(mj_core::transcript::TranscriptItem {
                stable_id: "item-1".into(),
                position: 4,
                latest_content_event_ordinal: Some(9),
                created_at_ms: 10,
                last_changed_at_ms: 20,
                body: mj_core::transcript::TranscriptBody::Agent {
                    chunks: vec![
                        serde_json::json!({"content": {"type": "text", "text": "added "}}),
                        serde_json::json!({"content": {"type": "text", "text": "the line"}}),
                    ],
                    streaming: false,
                },
            })],
            latest_seq: 9,
            execution: MaterializedExecutionState::Idle,
        })),
        ..FakeBackend::default()
    });
    let (app, _actions, _snapshot_tx, _bundles) = api_app(backend.clone(), |_| {});

    let response = app
        .oneshot(
            bearer(Request::get(
                "/api/v1/sessions/session-1/transcript?after_seq=3&limit=5000",
            ))
            .body(Body::empty())
            .unwrap(),
        )
        .await
        .unwrap();
    assert_eq!(response.status(), StatusCode::OK);
    let body = json_body(response).await;
    // A paging caller needs both halves of the cursor contract: the session it
    // is reading, and the sequence to continue from.
    assert_eq!(body["session_id"], "session-1");
    assert_eq!(body["next_after_seq"], 9);
    assert_eq!(body["latest_seq"], 9);
    assert_eq!(
        body["items"][0]["seq"], 9,
        "an agent message pages by its latest content, not by where it started"
    );
    assert_eq!(body["items"][0]["role"], "agent");
    assert_eq!(
        body["items"][0]["text"], "added the line",
        "a reading caller gets the message, not its chunks"
    );
    assert_eq!(body["items"][0]["body"]["kind"], "agent");
    assert_eq!(
        backend.transcript_limits.lock().unwrap().as_slice(),
        [MAX_TRANSCRIPT_LIMIT],
        "an oversized limit is clamped rather than refused"
    );
    assert_eq!(
        backend.transcript_filters.lock().unwrap().as_slice(),
        [(Vec::new(), false)],
        "the default API request still includes every role"
    );
}

#[tokio::test]
async fn transcript_accepts_one_or_repeated_role_query_parameters() {
    use mj_core::transcript::TranscriptRole;

    let backend = Arc::new(FakeBackend {
        transcript: Mutex::new(Some(TranscriptPage {
            next_after_seq: 0,
            items: Vec::new(),
            latest_seq: 0,
            execution: MaterializedExecutionState::Idle,
        })),
        ..FakeBackend::default()
    });
    let (app, _actions, _snapshot_tx, _bundles) = api_app(backend.clone(), |_| {});

    for path in [
        "/api/v1/sessions/session-1/transcript?role=agent",
        "/api/v1/sessions/session-1/transcript?role=agent&role=user",
    ] {
        let response = app
            .clone()
            .oneshot(bearer(Request::get(path)).body(Body::empty()).unwrap())
            .await
            .unwrap();
        assert_eq!(
            response.status(),
            StatusCode::OK,
            "{path}: {}",
            String::from_utf8_lossy(
                &axum::body::to_bytes(response.into_body(), usize::MAX)
                    .await
                    .unwrap()
            )
        );
    }
    assert_eq!(
        backend.transcript_filters.lock().unwrap().as_slice(),
        [
            (vec![TranscriptRole::Agent], false),
            (vec![TranscriptRole::Agent, TranscriptRole::User], false),
        ],
        "one role remains compatible and repeated role keys select both roles"
    );

    let response = app
        .oneshot(
            bearer(Request::get(
                "/api/v1/sessions/session-1/transcript?role=unrecognized",
            ))
            .body(Body::empty())
            .unwrap(),
        )
        .await
        .unwrap();
    assert_eq!(response.status(), StatusCode::BAD_REQUEST);
    let error = String::from_utf8(
        axum::body::to_bytes(response.into_body(), usize::MAX)
            .await
            .unwrap()
            .to_vec(),
    )
    .unwrap();
    assert!(error.contains("unrecognized"), "{error}");
}

#[tokio::test]
async fn finished_transcript_mode_implies_agent_role_and_rejects_other_roles() {
    let backend = Arc::new(FakeBackend {
        transcript: Mutex::new(Some(TranscriptPage {
            next_after_seq: 0,
            items: Vec::new(),
            latest_seq: 0,
            execution: MaterializedExecutionState::Idle,
        })),
        ..FakeBackend::default()
    });
    let (app, _actions, _snapshot_tx, _bundles) = api_app(backend.clone(), |_| {});

    let response = app
        .clone()
        .oneshot(
            bearer(Request::get(
                "/api/v1/sessions/session-1/transcript?finished_only=true",
            ))
            .body(Body::empty())
            .unwrap(),
        )
        .await
        .unwrap();
    assert_eq!(response.status(), StatusCode::OK);
    assert_eq!(
        backend.transcript_filters.lock().unwrap().as_slice(),
        [(vec![mj_core::transcript::TranscriptRole::Agent], true)]
    );

    let response = app
        .oneshot(
            bearer(Request::get(
                "/api/v1/sessions/session-1/transcript?finished_only=true&role=thought",
            ))
            .body(Body::empty())
            .unwrap(),
        )
        .await
        .unwrap();
    assert_eq!(response.status(), StatusCode::BAD_REQUEST);
    assert_eq!(backend.transcript_filters.lock().unwrap().len(), 1);
}
#[tokio::test]
async fn a_session_with_no_projection_row_has_no_transcript() {
    let (app, _actions, _snapshot_tx, _bundles) = api_app(Arc::new(FakeBackend::default()), |_| {});
    let response = app
        .oneshot(
            bearer(Request::get("/api/v1/sessions/session-1/transcript"))
                .body(Body::empty())
                .unwrap(),
        )
        .await
        .unwrap();
    assert_eq!(response.status(), StatusCode::NOT_FOUND);
}

#[tokio::test]
async fn suspend_interrupt_controls_start_cancellation_and_is_forwarded() {
    for (body, interrupt) in [
        (r#"{}"#, false),
        (r#"{"interrupt":true}"#, true),
        (r#"{"suspend_consent":{"interrupt":true}}"#, true),
    ] {
        let backend = Arc::new(FakeBackend::default());
        let (app, mut actions, _snapshot_tx, _bundles) = api_app(backend.clone(), |_| {});
        let response = mj_core::runtime::spawn(
            app.oneshot(
                bearer(Request::post("/api/v1/sessions/session-1/suspend"))
                    .header(CONTENT_TYPE, "application/json")
                    .body(Body::from(body))
                    .unwrap(),
            ),
        );
        let request = actions.recv().await.unwrap();
        assert!(
            matches!(request.action, ControllerAction::Suspend { interrupt: value, .. } if value == interrupt)
        );
        assert_eq!(
            backend.cancelled_starts.lock().unwrap().len(),
            usize::from(interrupt)
        );
        request
            .reply
            .send(super::super::ActionOutcome::accepted())
            .unwrap();
        assert_eq!(
            response.await.unwrap().unwrap().status(),
            StatusCode::ACCEPTED
        );
    }
}

#[tokio::test]
async fn suspend_forwards_typed_consent_without_publication_409() {
    let (app, mut actions, _snapshot_tx, _bundles) =
        api_app(Arc::new(FakeBackend::default()), |snapshot| {
            snapshot.sessions[0].publication_state =
                Some(mj_core::state::PublicationState::Unknown);
        });

    let response = mj_core::runtime::spawn(
        app.oneshot(
            bearer(Request::post("/api/v1/sessions/session-1/suspend"))
                .header(CONTENT_TYPE, "application/json")
                .body(Body::from(r#"{"discard_untracked":"Any"}"#))
                .unwrap(),
        ),
    );
    let request = actions.recv().await.unwrap();
    assert_eq!(
        request.action,
        ControllerAction::Suspend {
            interrupt: false,
            session_id: "session-1".into(),
            discard_untracked: mj_core::suspend_consent::UntrackedConsent::Any,
            abort_operations: mj_core::suspend_consent::OperationConsent::None,
            without_checkpoint: false,
            confirm_no_checkpoint: false,
            history_only: false,
        }
    );
    request
        .reply
        .send(super::super::ActionOutcome::accepted())
        .unwrap();
    let response = response.await.unwrap().unwrap();
    assert_eq!(response.status(), StatusCode::ACCEPTED);

    let (app, mut actions, _snapshot_tx, _bundles) =
        api_app(Arc::new(FakeBackend::default()), |snapshot| {
            snapshot.sessions[0].publication_state =
                Some(mj_core::state::PublicationState::Unknown);
            snapshot.sessions[0].is_subagent_session = true;
        });
    let response = mj_core::runtime::spawn(
        app.oneshot(
            bearer(Request::post("/api/v1/sessions/session-1/suspend"))
                .body(Body::empty())
                .unwrap(),
        ),
    );
    let request = actions.recv().await.unwrap();
    assert_eq!(
        request.action,
        ControllerAction::Suspend {
            interrupt: false,
            session_id: "session-1".into(),
            discard_untracked: mj_core::suspend_consent::UntrackedConsent::None,
            abort_operations: mj_core::suspend_consent::OperationConsent::None,
            without_checkpoint: false,
            confirm_no_checkpoint: false,
            history_only: false,
        }
    );
    request
        .reply
        .send(super::super::ActionOutcome::accepted())
        .unwrap();
    assert_eq!(
        response.await.unwrap().unwrap().status(),
        StatusCode::ACCEPTED
    );
}

/// A snapshot whose session-1 has one running sub-agent, child-1, and nothing
/// to publish.
fn with_a_running_subagent(snapshot: &mut ViewerSnapshot) {
    let mut child = snapshot.sessions[0].clone();
    child.id = "child-1".into();
    child.state = "running".into();
    child.subagent_session_ids.clear();
    snapshot.sessions[0].subagent_session_ids = vec!["child-1".into()];
    snapshot.sessions[0].publication_state = None;
    snapshot.sessions.push(child);
}

#[tokio::test]
async fn a_forced_close_ignores_active_subagents() {
    let (app, mut actions, _snapshot_tx, _bundles) =
        api_app(Arc::new(FakeBackend::default()), with_a_running_subagent);
    let response = mj_core::runtime::spawn(
        app.oneshot(
            bearer(Request::post("/api/v1/sessions/session-1/destroy"))
                .header(CONTENT_TYPE, "application/json")
                .body(Body::from(r#"{}"#))
                .unwrap(),
        ),
    );
    let request = actions.recv().await.unwrap();
    assert_eq!(
        request.action,
        ControllerAction::Destroy {
            session_id: "session-1".into(),
        }
    );
    request
        .reply
        .send(super::super::ActionOutcome::accepted())
        .unwrap();
    let response = response.await.unwrap().unwrap();
    assert_eq!(response.status(), StatusCode::ACCEPTED);
}

#[tokio::test]
async fn destroy_accepts_a_retired_harness_session_but_refuses_an_unknown_id() {
    let (app, mut actions, snapshots, _bundles) =
        api_app(Arc::new(FakeBackend::default()), |snapshot| {
            snapshot.retired_session_ids = BTreeSet::from(["retired-session".into()]).into();
        });

    let retired = ControllerAction::Destroy {
        session_id: "retired-session".into(),
    };
    let unknown = ControllerAction::Destroy {
        session_id: "unknown-session".into(),
    };
    {
        let snapshot = snapshots.borrow();
        assert!(snapshot.sessions.get("retired-session").is_none());
        validate_action(&retired, &snapshot).unwrap();
        assert_eq!(
            validate_action(&unknown, &snapshot).unwrap_err().status,
            StatusCode::NOT_FOUND
        );
        assert!(
            serde_json::to_value(&*snapshot)
                .unwrap()
                .get("retired_session_ids")
                .is_none()
        );
    }

    let response = app
        .clone()
        .oneshot(
            bearer(Request::post("/api/v1/sessions/unknown-session/destroy"))
                .body(Body::empty())
                .unwrap(),
        )
        .await
        .unwrap();
    assert_eq!(response.status(), StatusCode::NOT_FOUND);
    assert!(actions.try_recv().is_err());

    let response = mj_core::runtime::spawn(
        app.oneshot(
            bearer(Request::post("/api/v1/sessions/retired-session/destroy"))
                .body(Body::empty())
                .unwrap(),
        ),
    );
    let request = actions.recv().await.unwrap();
    assert_eq!(request.action, retired);
    request
        .reply
        .send(super::super::ActionOutcome::accepted())
        .unwrap();
    assert_eq!(
        response.await.unwrap().unwrap().status(),
        StatusCode::ACCEPTED
    );
}

#[tokio::test]
async fn a_forced_close_rejects_removed_delete_branch_field() {
    let (app, _actions, _snapshot_tx, _bundles) = api_app(Arc::new(FakeBackend::default()), |_| {});
    let response = app
        .oneshot(
            bearer(Request::post("/api/v1/sessions/session-1/destroy"))
                .header(CONTENT_TYPE, "application/json")
                .body(Body::from(r#"{"delete_branch":true}"#))
                .unwrap(),
        )
        .await
        .unwrap();
    assert_eq!(response.status(), StatusCode::UNPROCESSABLE_ENTITY);
}

#[test]
fn a_force_close_is_not_wire_representable() {
    // The browser viewer posts this enum to `/actions`, so a wire request
    // must not be able to ask for the destructive variant.
    assert!(
        serde_json::from_str::<ControllerAction>(r#"{"action":"destroy","session_id":"s"}"#)
            .is_err()
    );
}

#[tokio::test]
async fn cancel_turn_is_refused_when_there_is_no_turn_to_cancel() {
    let (app, _actions, _snapshot_tx, _bundles) = api_app(Arc::new(FakeBackend::default()), |_| {});
    let response = app
        .oneshot(
            bearer(Request::post("/api/v1/sessions/session-1/interrupt-turn"))
                .body(Body::empty())
                .unwrap(),
        )
        .await
        .unwrap();
    assert_eq!(response.status(), StatusCode::CONFLICT);
}

/// A wait for turn N ends when turn N or a later one has ended, and answers
/// about the latest one, since only its outcome is kept. The answer says which
/// turn it describes and which one was asked about (RVA-2).
#[tokio::test(start_paused = true)]
async fn wait_for_an_earlier_turn_names_the_later_turn_it_answers_about() {
    let backend = Arc::new(FakeBackend {
        turn_states: Mutex::new(vec![Some(TurnState {
            last_command_result: None,
            queued_command_ids: Vec::new(),
            execution: MaterializedExecutionState::Idle,
            active_turn: None,
            last_turn_outcome: Some(MaterializedTurnOutcome {
                work_facts: None,
                answered_through: None,
                diagnostic: None,
                usage: None,
                command_id: "prompt-2".into(),
                accepted_ordinal: Some(8),
                turn_start_position: Some(9),
                completed_ordinal: 12,
                completed_at_ms: 900,
                outcome: TurnOutcomeKind::Completed {
                    stop_reason: "end_turn".into(),
                },
            }),
        })]),
        summary: Some(TurnSummary {
            turn_number: 2,
            turn_started_at_ms: 100,
            last_changed_at_ms: 900,
            final_message: Some("the later reply".into()),
            tool_calls: 0,
        }),
        ..FakeBackend::default()
    });
    let (app, _actions, _snapshot_tx, _bundles) = api_app(backend, |_| {});

    let response = app
        .oneshot(
            bearer(Request::post("/api/v1/sessions/session-1/wait"))
                .header(CONTENT_TYPE, "application/json")
                .body(Body::from(r#"{"turn_id":5}"#))
                .unwrap(),
        )
        .await
        .unwrap();
    let body = json_body(response).await;
    assert_eq!(body["outcome"], "finished");
    assert_eq!(body["turn_id"], 8);
    assert_eq!(body["requested_turn_id"], 5);
    assert_eq!(body["final_message"], "the later reply");
}

#[tokio::test(start_paused = true)]
async fn wait_preserves_quota_diagnostic_without_scheduling_retry() {
    let diagnostic = mj_core::diagnostic::TurnDiagnostic::from_provider(&serde_json::json!({
        "code":"provider.auth_error", "message":"Five-hour usage limit exceeded; resets at 23:00 UTC.",
        "details":{"statusCode":403,"resetAt":"23:00 UTC"}
    })).unwrap();
    let mut turn = completed(5, "QuotaLimit");
    turn.diagnostic = Some(diagnostic.clone());
    turn.answered_through = Some(9);
    let backend = Arc::new(FakeBackend {
        turn_states: Mutex::new(vec![Some(TurnState {
            last_command_result: None,
            queued_command_ids: Vec::new(),
            execution: MaterializedExecutionState::Idle,
            active_turn: None,
            last_turn_outcome: Some(turn),
        })]),
        summary: Some(TurnSummary {
            turn_number: 1,
            turn_started_at_ms: 100,
            last_changed_at_ms: 500,
            final_message: None,
            tool_calls: 0,
        }),
        ..FakeBackend::default()
    });
    let (app, _actions, _snapshot_tx, _bundles) = api_app(backend, |_| {});
    let response = app
        .oneshot(
            bearer(Request::post("/api/v1/sessions/session-1/wait"))
                .header(CONTENT_TYPE, "application/json")
                .body(Body::from(r#"{"turn_id":5}"#))
                .unwrap(),
        )
        .await
        .unwrap();
    assert_eq!(response.status(), StatusCode::OK);
    let body = json_body(response).await;
    assert_eq!(body["outcome"], "quota_limit");
    assert_eq!(body["message"], diagnostic.message);
    assert_eq!(body["diagnostic"]["http_status"], 403);
    assert_eq!(body["diagnostic"]["reset_at"], "23:00 UTC");
    assert_eq!(body["session"]["last_turn_diagnostic"], body["diagnostic"]);
    assert!(body["capacity_retry"].is_null());
    assert!(
        body["session"]["last_turn_outcome"]
            .get("answered_through")
            .is_none()
    );
    assert!(
        body["session"]["last_turn_outcome"]
            .get("diagnostic")
            .is_none()
    );
}

#[tokio::test(start_paused = true)]
async fn wait_reports_a_timeout_rather_than_guessing_at_a_running_turn() {
    let backend = Arc::new(FakeBackend {
        turn_states: Mutex::new(vec![Some(TurnState {
            last_command_result: None,
            queued_command_ids: Vec::new(),
            execution: MaterializedExecutionState::Running { started_at_ms: 10 },
            active_turn: Some(MaterializedTurn {
                command_id: "prompt-1".into(),
                accepted_ordinal: Some(5),
                turn_start_position: 6,
                started_at_ms: 10,
                steered_into: None,
            }),
            last_turn_outcome: None,
        })]),
        ..FakeBackend::default()
    });
    let (app, _actions, _snapshot_tx, _bundles) = api_app(backend, |snapshot| {
        snapshot.sessions[0].pending_elicitations = vec![input_request()];
    });

    let response = app
        .oneshot(
            bearer(Request::post("/api/v1/sessions/session-1/wait"))
                .header(CONTENT_TYPE, "application/json")
                .body(Body::from(r#"{"turn_id":5,"timeout_secs":2}"#))
                .unwrap(),
        )
        .await
        .unwrap();
    assert_eq!(response.status(), StatusCode::OK);
    let body = json_body(response).await;
    assert_eq!(body["outcome"], "timeout");
    assert_eq!(body["turn_id"], 5);
    // Hard-won: DSH campaign E-2: timeout dropped the permission request, leaving the prompt caller with no way to know input was pending.
    assert_eq!(body["pending_elicitations"][0]["id"], "question-1");
}

/// A wait in progress when the daemon shuts down answers at once. An upgrade
/// handoff marks the answer so the client asks the next daemon; an explicit
/// stop does not, so a stopped daemon is not started again by its waiters.
// Hard-won: c87e5e88: wait clients lost handoff behavior during live daemon replacement.
#[tokio::test]
async fn a_wait_ended_by_an_upgrade_handoff_tells_its_client_to_ask_the_next_daemon() {
    for handoff in [true, false] {
        let backend = Arc::new(FakeBackend {
            turn_states: Mutex::new(vec![Some(TurnState {
                last_command_result: None,
                queued_command_ids: Vec::new(),
                execution: MaterializedExecutionState::Running { started_at_ms: 10 },
                active_turn: Some(MaterializedTurn {
                    command_id: "prompt-1".into(),
                    accepted_ordinal: Some(5),
                    turn_start_position: 6,
                    started_at_ms: 10,
                    steered_into: None,
                }),
                last_turn_outcome: None,
            })]),
            ..FakeBackend::default()
        });
        let (app, _actions, _snapshot_tx, _bundles) = api_app(backend.clone(), |_| {});
        let waiting = mj_core::runtime::spawn(
            app.oneshot(
                bearer(Request::post("/api/v1/sessions/session-1/wait"))
                    .header(CONTENT_TYPE, "application/json")
                    .body(Body::from(r#"{"turn_id":5,"timeout_secs":3600}"#))
                    .unwrap(),
            ),
        );
        tokio::time::sleep(Duration::from_millis(100)).await;
        assert!(!waiting.is_finished(), "the turn is still running");
        if handoff {
            assert!(
                backend.upgrade_gate.try_close(),
                "a waiting request does not hold the handoff"
            );
        }
        backend.shutdown.cancel();
        let response = tokio::time::timeout(Duration::from_secs(5), waiting)
            .await
            .expect("shutdown ends the wait at once")
            .unwrap()
            .unwrap();
        assert_eq!(response.status(), StatusCode::SERVICE_UNAVAILABLE);
        let marked = response
            .headers()
            .get(crate::server::UPGRADE_HEADER)
            .cloned();
        let body = json_body(response).await;
        if handoff {
            assert_eq!(marked.unwrap(), "pending");
            assert_eq!(body["code"], DAEMON_HANDOFF_CODE);
        } else {
            assert!(marked.is_none(), "an explicit stop is not a handoff");
            assert!(body.get("code").is_none(), "{body}");
        }
    }
}

/// A handoff tears the daemon down in no fixed order. When the session feed
/// closes before the shutdown signal reaches a wait, the wait still sends its
/// client to the next daemon; in a lab one of eight waiters failed this way.
// Hard-won: 4ce83357: a handoff waiter failed when its feed closed before shutdown signal.
#[tokio::test]
async fn a_wait_whose_feed_closes_during_a_handoff_still_sends_its_client_on() {
    let backend = Arc::new(FakeBackend {
        turn_states: Mutex::new(vec![Some(TurnState {
            last_command_result: None,
            queued_command_ids: Vec::new(),
            execution: MaterializedExecutionState::Running { started_at_ms: 10 },
            active_turn: Some(MaterializedTurn {
                command_id: "prompt-1".into(),
                accepted_ordinal: Some(5),
                turn_start_position: 6,
                started_at_ms: 10,
                steered_into: None,
            }),
            last_turn_outcome: None,
        })]),
        ..FakeBackend::default()
    });
    let (app, _actions, snapshot_tx, _bundles) = api_app(backend.clone(), |_| {});
    let waiting = mj_core::runtime::spawn(
        app.oneshot(
            bearer(Request::post("/api/v1/sessions/session-1/wait"))
                .header(CONTENT_TYPE, "application/json")
                .body(Body::from(r#"{"turn_id":5,"timeout_secs":3600}"#))
                .unwrap(),
        ),
    );
    tokio::time::sleep(Duration::from_millis(100)).await;
    assert!(!waiting.is_finished(), "the turn is still running");
    assert!(backend.upgrade_gate.try_close());
    // The feed closes first; the shutdown signal has not arrived.
    drop(snapshot_tx);
    let response = tokio::time::timeout(Duration::from_secs(5), waiting)
        .await
        .expect("a closed feed ends the wait")
        .unwrap()
        .unwrap();
    assert_eq!(response.status(), StatusCode::SERVICE_UNAVAILABLE);
    assert_eq!(
        response
            .headers()
            .get(crate::server::UPGRADE_HEADER)
            .unwrap(),
        "pending"
    );
    assert_eq!(json_body(response).await["code"], DAEMON_HANDOFF_CODE);
}

/// An event stream that an upgrade handoff ends names the cursor it reached,
/// so its client resumes on the next daemon without losing an event.
// Hard-won: c87e5e88: event clients could not resume after a daemon handoff.
#[tokio::test]
async fn an_event_stream_ended_by_a_handoff_names_the_cursor_to_resume_from() {
    let backend = Arc::new(FakeBackend::default());
    backend.events.lock().unwrap().push(error_event(4));
    let (app, _actions, _snapshots, _bundles) = api_app(backend.clone(), |_| {});
    let response = app
        .oneshot(
            bearer(Request::get("/api/v1/events?after_seq=2"))
                .body(Body::empty())
                .unwrap(),
        )
        .await
        .unwrap();
    assert_eq!(response.status(), StatusCode::OK);
    let mut body = response.into_body();
    let frame = tokio::time::timeout(Duration::from_secs(2), body.frame())
        .await
        .unwrap()
        .unwrap()
        .unwrap();
    assert!(
        std::str::from_utf8(frame.data_ref().unwrap())
            .unwrap()
            .contains("id: 4")
    );
    assert!(backend.upgrade_gate.try_close());
    backend.shutdown.cancel();
    let rest = tokio::time::timeout(Duration::from_secs(2), body.collect())
        .await
        .unwrap()
        .unwrap()
        .to_bytes();
    let rest = std::str::from_utf8(&rest).unwrap();
    assert!(
        rest.contains(&format!("event: {DAEMON_HANDOFF_CODE}")),
        "{rest}"
    );
    assert!(
        rest.contains("id: 4"),
        "resume after the last event sent: {rest}"
    );
}

// Hard-won: a1d7b484: a harness that answered nothing was reported as a finished turn.
#[test]
fn stop_reasons_map_to_outcomes_and_unknown_ones_stay_visible() {
    assert_eq!(map_stop_reason("end_turn"), (WaitOutcome::Finished, None));
    assert_eq!(map_stop_reason("EndTurn"), (WaitOutcome::Finished, None));
    assert_eq!(map_stop_reason("cancelled"), (WaitOutcome::Cancelled, None));
    assert_eq!(
        map_stop_reason("ModelCapacity"),
        (WaitOutcome::Error, Some("ModelCapacity".to_owned()))
    );
    assert_eq!(
        map_stop_reason("refusal"),
        (WaitOutcome::Error, Some("refusal".to_owned())),
        "an unrecognized ending must not be reported as success"
    );
    assert_eq!(
        map_stop_reason(mj_core::acp::AWAITING_INPUT_STOP_REASON),
        (WaitOutcome::InputRequired, None)
    );
    assert_eq!(
        map_stop_reason(mj_core::acp::INFERRED_FINISHED_STOP_REASON),
        (WaitOutcome::Finished, None)
    );
    // A prompt the harness ended without answering is an error a script can
    // recognize by name, not a finished turn (#970).
    assert_eq!(
        map_stop_reason("prompt_unanswered"),
        (WaitOutcome::Error, Some("prompt_unanswered".to_owned()))
    );
}

/// A turn the worker failed because the harness produced nothing must reach
/// `mj wait` as an error carrying both the name and the explanation, the same
/// way a stalled turn does.
// Hard-won: a1d7b484: a harness that answered nothing was reported as a finished turn.
#[test]
fn an_unanswered_turn_reaches_wait_as_a_named_error() {
    let mut outcome = completed(7, "prompt_unanswered");
    outcome.diagnostic = Some(mj_core::diagnostic::TurnDiagnostic {
        message: "ACP prompt returned no session updates: Claude Code ended the turn without \
                  producing any message, thought or tool call"
            .into(),
        code: Some("prompt_unanswered".into()),
        http_status: None,
        reset_at: None,
        retry_after_seconds: None,
        login_fingerprint: None,
    });
    let decision = WaitDecision::from_outcome(&outcome);
    assert_eq!(decision.outcome, WaitOutcome::Error);
    assert_eq!(decision.stop_reason.as_deref(), Some("prompt_unanswered"));
    assert!(
        decision
            .message
            .as_deref()
            .is_some_and(|message| message.contains("without producing any message")),
        "{:?}",
        decision.message
    );
}

fn completed(accepted_ordinal: u64, stop_reason: &str) -> MaterializedTurnOutcome {
    MaterializedTurnOutcome {
        work_facts: None,
        answered_through: None,
        diagnostic: None,
        usage: None,
        command_id: format!("prompt-{accepted_ordinal}"),
        accepted_ordinal: Some(accepted_ordinal),
        turn_start_position: Some(accepted_ordinal + 1),
        completed_ordinal: accepted_ordinal + 2,
        completed_at_ms: 500,
        outcome: TurnOutcomeKind::Completed {
            stop_reason: stop_reason.into(),
        },
    }
}

fn idle(outcome: Option<MaterializedTurnOutcome>) -> WaitObservation {
    WaitObservation {
        lifecycle: Some(ViewerLifecycleCategory::Live),
        execution: MaterializedExecutionState::Idle,
        last_turn_outcome: outcome,
        ..WaitObservation::default()
    }
}

/// A wait must never conclude that a turn finished from a state that only
/// says nobody can see the session. `mj wait` and the sub-agent wait share
/// this one decision. A session the daemon has no live view of reports what
/// its durable record last knew as `Unknown`, which is never idle.
// Hard-won: a11622fe: an unaccounted session could still own work that a false finish would endanger.
#[test]
fn a_wait_never_concludes_finished_while_the_session_is_unaccounted_for() {
    let request = WaitRequest::default();

    // The #1025 window: the durable record says a turn is running and the
    // daemon has no live view. The wait keeps waiting.
    let (config, state) = sample_config_state();
    let snapshot = ViewerSnapshot::from_config_state(&config, &state, 1);
    let mut session = snapshot.sessions[0].clone();
    session.capabilities.prompt = true;
    session.activity_state = Some(mj_core::activity::while_disconnected(
        MaterializedExecutionState::Running { started_at_ms: 1 },
        Some(1),
    ));
    let durable = TurnState {
        last_command_result: None,
        queued_command_ids: Vec::new(),
        execution: MaterializedExecutionState::Running { started_at_ms: 1 },
        active_turn: Some(MaterializedTurn {
            command_id: "api-1".into(),
            accepted_ordinal: Some(7),
            turn_start_position: 8,
            started_at_ms: 1,
            steered_into: None,
        }),
        last_turn_outcome: Some(completed(5, "end_turn")),
    };
    let running = build_observation(&snapshot, &session, None, Some(&durable), None);
    assert_eq!(resolve_wait(&running, &request), None);

    // Queued work behind a finished turn is not an ending for "newest turn".
    let queued = WaitObservation {
        execution: MaterializedExecutionState::Idle,
        active_turn: None,
        queued: vec!["prompt-9".into()],
        last_turn_outcome: Some(completed(7, "end_turn")),
        ..WaitObservation::default()
    };
    assert_eq!(resolve_wait(&queued, &request), None);

    // And the states a session can report while unaccounted for are never
    // idle and always hold work, so nothing downstream can read completion
    // into them either.
    for state in [
        mj_core::activity::ActivityState::Unknown {
            last_known: Box::new(mj_core::activity::ActivityState::Turn {
                started_at_ms: Some(1),
                last_activity_at_ms: None,
            }),
            since_ms: Some(2),
        },
        mj_core::activity::ActivityState::Unknown {
            last_known: Box::new(mj_core::activity::ActivityState::Idle { since_ms: None }),
            since_ms: None,
        },
        mj_core::activity::ActivityState::Unrecognized,
    ] {
        assert!(!state.is_idle(), "{state:?}");
        assert!(state.has_work_in_flight(), "{state:?}");
    }
}

/// `mj wait` with no turn must not say "finished" while the session is still
/// provisioning, or is live but not yet able to take a prompt (a resume that
/// has not reattached): the next prompt would be refused.
// Hard-won: 942fa9c5: wait said finished while provisioning or reattachment still blocked prompts.
#[test]
fn a_wait_without_a_turn_waits_until_the_session_can_take_a_prompt() {
    let request = WaitRequest {
        return_on_input: false,
        turn_id: None,
        timeout_secs: None,
    };
    let mut starting = idle(None);
    starting.lifecycle = Some(ViewerLifecycleCategory::Starting);
    starting.cannot_take_prompt = true;
    assert_eq!(resolve_wait(&starting, &request), None);

    let mut reattaching = idle(Some(completed(3, "end_turn")));
    reattaching.cannot_take_prompt = true;
    assert_eq!(resolve_wait(&reattaching, &request), None);

    let ready = idle(None);
    assert_eq!(
        resolve_wait(&ready, &request).map(|decision| decision.outcome),
        Some(WaitOutcome::Finished)
    );
}

/// Launch finding R3-1: `mj wait` with no turn, run right after
/// `mj new ... "<prompt>"`, answered "finished" with `chat_phase idle` while
/// the first prompt was still waiting to be submitted. The session was
/// attached and idle, but the prompt `mj new` handed over had not become a
/// turn yet. That prompt is work in flight, like a running turn.
// Hard-won: 0c9916a1: wait answered finished before the create-time prompt was submitted.
#[tokio::test(start_paused = true)]
async fn a_wait_right_after_creating_with_a_prompt_waits_for_that_prompt() {
    let idle_session = || {
        Some(TurnState {
            last_command_result: None,
            queued_command_ids: Vec::new(),
            execution: MaterializedExecutionState::Idle,
            active_turn: None,
            last_turn_outcome: None,
        })
    };
    let can_take_prompt = |snapshot: &mut ViewerSnapshot| {
        snapshot.sessions[0].capabilities.prompt = true;
    };
    let wait = |app: axum::Router| async move {
        let response = app
            .oneshot(
                bearer(Request::post("/api/v1/sessions/session-1/wait"))
                    .header(CONTENT_TYPE, "application/json")
                    .body(Body::from(r#"{"timeout_secs":2}"#))
                    .unwrap(),
            )
            .await
            .unwrap();
        assert_eq!(response.status(), StatusCode::OK);
        json_body(response).await
    };

    let queued_first_prompt = Arc::new(FakeBackend {
        turn_states: Mutex::new(vec![idle_session()]),
        start_status: Some(StartStatus::Pending),
        ..FakeBackend::default()
    });
    let (app, _actions, _snapshot_tx, _bundles) = api_app(queued_first_prompt, can_take_prompt);
    let body = wait(app).await;
    assert_eq!(
        body["outcome"], "timeout",
        "the first prompt has not been answered yet: {body}"
    );

    // With nothing handed over at creation, an idle session that can take a
    // prompt has nothing to wait for.
    let nothing_queued = Arc::new(FakeBackend {
        turn_states: Mutex::new(vec![idle_session()]),
        ..FakeBackend::default()
    });
    let (app, _actions, _snapshot_tx, _bundles) = api_app(nothing_queued, can_take_prompt);
    assert_eq!(wait(app).await["outcome"], "finished");
}

#[test]
fn an_earlier_prompt_s_outcome_never_answers_a_later_prompt_s_wait() {
    let request = WaitRequest {
        return_on_input: false,
        turn_id: Some(12),
        timeout_secs: None,
    };
    // Prompt A was accepted at 10 and finished while B, accepted at 12, is
    // still queued. Idle plus "newest turn" would answer with A's ending.
    assert_eq!(
        resolve_wait(&idle(Some(completed(10, "end_turn"))), &request),
        None
    );
    let decision = resolve_wait(&idle(Some(completed(12, "end_turn"))), &request)
        .expect("B's own outcome ends the wait");
    assert_eq!(decision.outcome, WaitOutcome::Finished);
    assert_eq!(decision.turn_id, Some(12));
}

#[test]
fn a_legacy_capacity_outcome_only_ends_the_wait_once_no_retry_is_armed() {
    let request = WaitRequest {
        return_on_input: false,
        turn_id: Some(10),
        timeout_secs: None,
    };
    let mut pending = idle(Some(completed(10, "ModelCapacity")));
    // Older workers named the retry after the completion ordinal too, with
    // the `capacity-retry-` prefix.
    pending.capacity_retry = Some(CapacityRetry {
        attempt: 1,
        retry_at_ms: 60_000,
        command_id: "capacity-retry-12".into(),
        submitted: false,
    });
    assert_eq!(
        resolve_wait(&pending, &request),
        None,
        "the worker will retry, so the caller must not prompt over it"
    );

    let settled = idle(Some(completed(10, "ModelCapacity")));
    assert_eq!(
        resolve_wait(&settled, &request).unwrap().outcome,
        WaitOutcome::Error
    );
}

#[test]
fn server_retry_assessment_and_generic_retry_keep_the_wait_open() {
    let request = WaitRequest {
        turn_id: Some(10),
        ..WaitRequest::default()
    };
    for stop_reason in ["end_turn", "error"] {
        let turn = completed(10, stop_reason);
        let mut pending = idle(Some(turn.clone()));
        pending.turn_assessment = Some(assessment_of(
            &turn,
            mj_core::assessment::Status::Pending,
            None,
        ));
        assert_eq!(resolve_wait(&pending, &request), None);
        pending.turn_assessment = Some(assessment_of(
            &turn,
            mj_core::assessment::Status::Scheduled,
            Some(mj_core::assessment::Action::RetryProvider),
        ));
        pending.capacity_retry = Some(CapacityRetry {
            attempt: 1,
            retry_at_ms: 60_000,
            command_id: format!("server-retry-{}", turn.completed_ordinal),
            submitted: false,
        });
        assert_eq!(resolve_wait(&pending, &request), None);
        pending.capacity_retry = None;
        assert!(resolve_wait(&pending, &request).is_some());
    }
}

/// What a wait decides from while the daemon holds a live, connected view of
/// the worker: the projection and the operational state the worker published,
/// read through the same `build_observation` the wait loop uses.
fn live_observation(
    materialized: mj_core::state::MaterializedSession,
    operational: mj_core::relay::RelayOperationalState,
) -> WaitObservation {
    let (config, state) = sample_config_state();
    let snapshot = ViewerSnapshot::from_config_state(&config, &state, 1);
    let mut session = snapshot.sessions[0].clone();
    session.capabilities.prompt = true;
    let live = ManagedSessionView {
        attention: Default::default(),
        connected: true,
        connection_generation: 1,
        error: None,
        snapshot: Some(mj_core::state::ManagedSessionSnapshot {
            window: mj_core::state::ProjectionWindow::of(&materialized),
            materialized,
            operational: operational.into(),
            subagent_requests: Default::default(),
            subagent_completions: Default::default(),
            subagent_peer_accepted_requests: Default::default(),
            subagent_queue_error: None,
            latest_credential_sync_signal: None,
            worker_build: None,
        }),
    };
    build_observation(&snapshot, &session, Some(&live), None, None)
}

/// The operational state a worker publishes, reporting `activity`.
fn worker_state(
    activity: mj_core::activity::ActivityState,
) -> mj_core::relay::RelayOperationalState {
    let root = tempfile::tempdir().unwrap();
    let mut operational = mj_worker::relay::DurableRelay::open(root.path(), "session-1", "test")
        .unwrap()
        .operational_state();
    operational.activity = Some(activity);
    operational
}

/// The worker's assessment record for `turn`.
fn assessment_of(
    turn: &MaterializedTurnOutcome,
    status: mj_core::assessment::Status,
    action: Option<mj_core::assessment::Action>,
) -> mj_core::assessment::TurnAssessment {
    let mut assessment = mj_core::assessment::TurnAssessment::pending(
        turn.command_id.clone(),
        turn.completed_ordinal,
        turn.completed_at_ms,
        mj_core::activity::verdict::CompletionEvidence::bounded("end_turn", None),
    );
    assessment.status = status;
    assessment.action = action;
    assessment
}

/// A backend that can read back a finished turn's summary.
fn summarizing_backend() -> Arc<dyn SubagentBackend> {
    Arc::new(FakeBackend {
        summary: Some(TurnSummary {
            turn_number: 1,
            turn_started_at_ms: 100,
            last_changed_at_ms: 900,
            final_message: Some("Done.".into()),
            tool_calls: 0,
        }),
        ..FakeBackend::default()
    })
}

fn projection_with(outcome: MaterializedTurnOutcome) -> mj_core::state::MaterializedSession {
    let mut materialized = mj_core::state::MaterializedSession::empty("session-1");
    materialized.last_turn_outcome = Some(outcome);
    materialized
}

/// Session 979dc: prompt turn 20 ended while a build ran in the background,
/// and Jev said Wait. The build finished, Claude Code ran a turn of its own and
/// ended it, and Jev said Uncertain about that one. The worker kept the Wait it
/// had recorded against turn 20, as a worker older than this fix still does.
/// The session is idle, so a session wait answers, and a wait on turn 20
/// answers with how turn 20 ended.
// Hard-won: #1304: a stored expect-continuation verdict held every wait on an idle session open.
#[test]
fn a_stored_expect_continuation_verdict_holds_no_wait_on_an_idle_session() {
    use mj_core::activity::{ActivityState, verdict};
    use mj_core::assessment::{Action, Status};
    let turn = MaterializedTurnOutcome {
        work_facts: None,
        answered_through: None,
        diagnostic: None,
        usage: None,
        command_id: "api-b098".into(),
        accepted_ordinal: Some(20),
        turn_start_position: Some(21),
        completed_ordinal: 6449,
        completed_at_ms: 500,
        outcome: TurnOutcomeKind::Completed {
            stop_reason: "end_turn".into(),
        },
    };
    let mut operational = worker_state(ActivityState::Idle {
        since_ms: Some(900),
    });
    operational.turn_completion = Some(verdict::TurnCompletion {
        command_id: "api-b098".into(),
        completed_ordinal: 6449,
        decision: verdict::Decision::ExpectContinuation,
    });
    let mut harness_turn = assessment_of(
        &MaterializedTurnOutcome {
            command_id: "harness-turn-6451".into(),
            completed_ordinal: 6460,
            ..turn.clone()
        },
        Status::Assessed,
        Some(Action::Uncertain),
    );
    harness_turn.reason = "assessment_uncertain".into();
    operational.assessment = Some(std::sync::Arc::new(harness_turn));
    let observation = live_observation(projection_with(turn), operational);

    assert_eq!(
        resolve_wait(&observation, &WaitRequest::default()).map(|decision| decision.outcome),
        Some(WaitOutcome::Finished),
        "the session is idle"
    );
    let decision = resolve_wait(
        &observation,
        &WaitRequest {
            turn_id: Some(20),
            ..WaitRequest::default()
        },
    )
    .expect("turn 20 ended");
    assert_eq!(decision.outcome, WaitOutcome::Finished);
    assert_eq!(decision.turn_id, Some(20));
}

/// Session b0522: after prompt turn 7 ended, the harness ran a turn of its own
/// for hours. That turn is the session's work, not turn 7's: a wait on turn 7
/// answers at turn 7's end and reports the running turn as what comes next,
/// and a session wait follows the session until that turn settles.
// Hard-won: #1304: a turn the harness started itself held a wait on the prompted turn open.
#[tokio::test]
async fn a_turn_the_harness_starts_itself_holds_only_the_session_wait() {
    use mj_core::activity::ActivityState;
    let mut materialized = projection_with(completed(7, "end_turn"));
    // The projection marks a turn the harness opened as Running, with no
    // turn record of its own.
    materialized.execution = MaterializedExecutionState::Running {
        started_at_ms: 1_000,
    };
    let harness_turn = ActivityState::Turn {
        started_at_ms: Some(1_000),
        last_activity_at_ms: Some(2_000),
    };
    let observation = live_observation(materialized.clone(), worker_state(harness_turn.clone()));
    let on_turn_7 = WaitRequest {
        turn_id: Some(7),
        ..WaitRequest::default()
    };
    let decision = resolve_wait(&observation, &on_turn_7).expect("turn 7 ended");
    assert_eq!(decision.outcome, WaitOutcome::Finished);
    assert_eq!(decision.turn_id, Some(7));
    assert_eq!(
        resolve_wait(&observation, &WaitRequest::default()),
        None,
        "the session is still working"
    );
    let (config, state) = sample_config_state();
    let snapshot = ViewerSnapshot::from_config_state(&config, &state, 1);
    let backend = summarizing_backend();
    let response = finish_wait(
        &backend,
        "session-1",
        &snapshot.sessions[0],
        observation,
        decision,
        None,
    )
    .await
    .unwrap();
    assert_eq!(
        response.next,
        Some(harness_turn),
        "what the session does next"
    );

    materialized.execution = MaterializedExecutionState::Idle;
    let settled = live_observation(
        materialized,
        worker_state(ActivityState::Idle {
            since_ms: Some(3_000),
        }),
    );
    assert_eq!(
        resolve_wait(&settled, &WaitRequest::default()).map(|decision| decision.outcome),
        Some(WaitOutcome::Finished)
    );
}

/// The provider refused turn 10 and Jev judged the failure transient, so the
/// worker sends the request again. Turn 10 has not ended while that retry is
/// armed, queued or running; the retry's own ending answers for it. A retry
/// the worker armed for some other turn does not hold turn 10.
// Hard-won: #1304: a wait on a turn answered while the worker's retry of that turn was still running.
// Hard-won: 70b45ac58: waits treated a worker's restart continuation as a final interrupted turn.
// Hard-won: 7c195cfd8: steering hid the continuation from the wait policy.
#[test]
fn a_wait_on_a_turn_follows_the_workers_retry_of_it() {
    use mj_core::activity::ActivityState;
    for restarting in [false, true] {
        let mut refused = completed(10, "end_turn");
        if restarting {
            refused.outcome = TurnOutcomeKind::Interrupted {
                reason: Some(mj_core::event_outcome::OutcomeReason::WorkerRestarted),
                message: "worker restarted".into(),
            };
        }
        let retry_id = if restarting {
            mj_core::continuation::restart_continuation_id(&refused.command_id)
        } else {
            format!("server-retry-{}", refused.completed_ordinal)
        };
        let retry_accepted = if restarting { 10 } else { 15 };
        let on_turn_10 = WaitRequest {
            turn_id: Some(10),
            ..WaitRequest::default()
        };
        let armed_for = |command_id: &str| {
            let mut operational = worker_state(ActivityState::Retry);
            operational.capacity_retry = Some(CapacityRetry {
                attempt: 1,
                retry_at_ms: 60_000,
                command_id: command_id.into(),
                submitted: false,
            });
            live_observation(projection_with(refused.clone()), operational)
        };
        if !restarting {
            assert_eq!(resolve_wait(&armed_for(&retry_id), &on_turn_10), None);
        }

        let retry_turn = MaterializedTurn {
            command_id: retry_id.clone(),
            accepted_ordinal: Some(retry_accepted),
            turn_start_position: 16,
            started_at_ms: 2_000,
            steered_into: None,
        };
        let mut queued = projection_with(refused.clone());
        queued.queued_prompts = vec![mj_core::state::MaterializedQueuedPrompt {
            command_id: retry_id.clone(),
            kind: Default::default(),
            content: Vec::new(),
            queued_at_ms: 2_000,
            accepted_ordinal: Some(retry_accepted),
        }];
        assert_eq!(
            resolve_wait(
                &live_observation(queued, worker_state(ActivityState::Idle { since_ms: None })),
                &on_turn_10
            ),
            None,
            "the retry is queued"
        );
        let mut running = projection_with(refused.clone());
        running.execution = MaterializedExecutionState::Running {
            started_at_ms: 2_000,
        };
        running.active_turn = Some(retry_turn);
        let turn = ActivityState::Turn {
            started_at_ms: Some(2_000),
            last_activity_at_ms: Some(2_500),
        };
        assert_eq!(
            resolve_wait(
                &live_observation(running.clone(), worker_state(turn.clone())),
                &on_turn_10
            ),
            None,
            "the retry is running"
        );

        if restarting {
            let active = running.active_turn.as_mut().unwrap();
            active.command_id = "other-running-turn".into();
            active.steered_into = Some(mj_core::continuation::restart_continuation_id(&retry_id));
            assert_eq!(
                resolve_wait(&live_observation(running, worker_state(turn)), &on_turn_10),
                None,
                "the continuation steered into another turn still carries the request"
            );
        }

        let retried = MaterializedTurnOutcome {
            command_id: retry_id,
            accepted_ordinal: Some(retry_accepted),
            turn_start_position: Some(16),
            completed_ordinal: 20,
            outcome: TurnOutcomeKind::Completed {
                stop_reason: "end_turn".into(),
            },
            ..refused.clone()
        };
        if restarting {
            let (config, state) = sample_config_state();
            let viewer = ViewerSnapshot::from_config_state(&config, &state, 1);
            let session = &viewer.sessions[0];
            let mut durable = TurnState {
                last_command_result: None,
                execution: MaterializedExecutionState::Idle,
                active_turn: None,
                last_turn_outcome: Some(refused.clone()),
                queued_command_ids: vec![retried.command_id.clone()],
            };
            let observe =
                |turn: &TurnState| build_observation(&viewer, session, None, Some(turn), None);
            assert_eq!(
                resolve_wait(&observe(&durable), &on_turn_10),
                None,
                "a committed queued continuation holds the original turn without a worker snapshot"
            );
            durable.queued_command_ids.clear();
            let decision = resolve_wait(&observe(&durable), &on_turn_10)
                .expect("an interruption without a continuation ends the wait");
            assert_eq!(decision.outcome, WaitOutcome::Error);
            assert_eq!(decision.turn_id, Some(10));

            for (outcome, expected) in [
                (retried.outcome.clone(), WaitOutcome::Finished),
                (
                    TurnOutcomeKind::Interrupted {
                        reason: Some(mj_core::event_outcome::OutcomeReason::RequestedCancellation),
                        message: "cancelled".into(),
                    },
                    WaitOutcome::Cancelled,
                ),
            ] {
                durable.last_turn_outcome = Some(MaterializedTurnOutcome {
                    outcome,
                    ..retried.clone()
                });
                let decision = resolve_wait(&observe(&durable), &on_turn_10)
                    .expect("the committed continuation outcome ends the wait");
                assert_eq!(decision.outcome, expected);
                assert_eq!(decision.turn_id, Some(10));
            }
        }
        let settled = live_observation(
            projection_with(retried),
            worker_state(ActivityState::Idle { since_ms: None }),
        );
        if restarting {
            assert!(
                resolve_wait(
                    &settled,
                    &WaitRequest {
                        turn_id: Some(11),
                        ..WaitRequest::default()
                    }
                )
                .is_none(),
                "recovery of A must not answer a later queued B"
            );
        }
        let decision = resolve_wait(&settled, &on_turn_10).expect("the retry ended");
        assert_eq!(decision.outcome, WaitOutcome::Finished);
        assert_eq!(decision.turn_id, Some(retry_accepted));

        assert_eq!(
            resolve_wait(&armed_for("server-retry-30"), &on_turn_10)
                .map(|decision| decision.outcome),
            Some(if restarting {
                WaitOutcome::Error
            } else {
                WaitOutcome::Finished
            }),
            "a retry of another turn does not resend turn 10"
        );
    }
}

/// The turn's own assessment record is the owner of Jev's verdict on it. A
/// verdict that the reply asks the user something ends the wait as
/// `input_required`; while Jev is still reading the reply, the turn has not
/// ended; a verdict about some other turn says nothing about this one.
#[test]
fn a_wait_reads_jev_s_verdict_from_the_turn_s_own_assessment() {
    use mj_core::activity::ActivityState;
    use mj_core::assessment::{Action, Status};
    let turn = completed(7, "end_turn");
    let idle = || worker_state(ActivityState::Idle { since_ms: None });
    let observe = |assessment: mj_core::assessment::TurnAssessment| {
        let mut operational = idle();
        operational.retry_assessment_pending =
            matches!(assessment.status, Status::Pending | Status::Failed);
        operational.assessment = Some(std::sync::Arc::new(assessment));
        live_observation(projection_with(turn.clone()), operational)
    };
    for request in [
        WaitRequest::default(),
        WaitRequest {
            turn_id: Some(7),
            ..WaitRequest::default()
        },
    ] {
        let decision = resolve_wait(
            &observe(assessment_of(
                &turn,
                Status::Assessed,
                Some(Action::AwaitInput),
            )),
            &request,
        )
        .expect("Jev answered");
        assert_eq!(decision.outcome, WaitOutcome::InputRequired);
        assert_eq!(
            decision.stop_reason.as_deref(),
            Some(mj_core::acp::AWAITING_INPUT_STOP_REASON)
        );
        assert!(decision.turn.is_some(), "the reply is still the turn's");

        assert_eq!(
            resolve_wait(
                &observe(assessment_of(&turn, Status::Pending, None)),
                &request
            ),
            None,
            "Jev is still reading the reply"
        );
        // A failed check retries minutes later, without limit; the turn ends
        // with what the harness said rather than waiting on it.
        let failed = resolve_wait(
            &observe(assessment_of(&turn, Status::Failed, None)),
            &request,
        )
        .expect("a failed check holds no wait");
        assert_eq!(failed.outcome, WaitOutcome::Finished);
    }

    let other_turn = MaterializedTurnOutcome {
        command_id: "harness-turn-30".into(),
        completed_ordinal: 31,
        ..turn.clone()
    };
    for status in [Status::Pending, Status::Assessed] {
        assert_eq!(
            resolve_wait(
                &observe(assessment_of(&other_turn, status, Some(Action::AwaitInput))),
                &WaitRequest {
                    turn_id: Some(7),
                    ..WaitRequest::default()
                }
            )
            .map(|decision| decision.outcome),
            Some(WaitOutcome::Finished),
            "a verdict about another turn says nothing about turn 7"
        );
    }
}

/// The projection can keep saying Running after a turn ended, with nothing the
/// worker can see behind it: no prompt, no turn of the harness's own, no step.
/// The worker's activity owns "is the session settled", and it says idle.
#[test]
fn a_session_wait_follows_the_workers_activity_over_a_stale_running_flag() {
    let mut materialized = projection_with(completed(7, "end_turn"));
    materialized.execution = MaterializedExecutionState::Running { started_at_ms: 1 };
    let observation = live_observation(
        materialized,
        worker_state(mj_core::activity::ActivityState::Idle { since_ms: None }),
    );
    assert_eq!(
        observation.execution,
        MaterializedExecutionState::Running { started_at_ms: 1 }
    );
    assert_eq!(
        resolve_wait(&observation, &WaitRequest::default()).map(|decision| decision.outcome),
        Some(WaitOutcome::Finished)
    );
}

#[test]
fn rejections_stopped_sessions_and_an_empty_session_each_end_the_wait() {
    let anything = WaitRequest::default();

    let mut rejected = idle(None);
    rejected.last_turn_outcome = Some(MaterializedTurnOutcome {
        work_facts: None,
        answered_through: None,
        diagnostic: None,
        usage: None,
        command_id: "prompt-1".into(),
        accepted_ordinal: Some(4),
        turn_start_position: None,
        completed_ordinal: 5,
        completed_at_ms: 10,
        outcome: TurnOutcomeKind::Rejected {
            reason: None,
            message: "transport failed".into(),
        },
    });
    let decision = resolve_wait(&rejected, &anything).unwrap();
    assert_eq!(decision.outcome, WaitOutcome::Error);
    assert_eq!(decision.message.as_deref(), Some("transport failed"));

    let mut stopped = idle(Some(completed(10, "end_turn")));
    stopped.lifecycle = Some(ViewerLifecycleCategory::Suspended);
    assert_eq!(
        resolve_wait(&stopped, &anything).unwrap().outcome,
        WaitOutcome::Stopped,
        "a stopped session cannot finish a turn, whatever its last one did"
    );

    let decision = resolve_wait(&idle(None), &anything).unwrap();
    assert_eq!(decision.outcome, WaitOutcome::Finished);
    assert_eq!(
        decision.turn_id, None,
        "an idle session with nothing queued has no turn to name"
    );

    let mut running = idle(None);
    running.execution = MaterializedExecutionState::Running { started_at_ms: 1 };
    running.activity = mj_core::activity::ActivityState::Turn {
        started_at_ms: Some(1),
        last_activity_at_ms: None,
    };
    assert_eq!(resolve_wait(&running, &anything), None);

    let mut queued = idle(Some(completed(10, "end_turn")));
    queued.queued = vec!["prompt-11".into()];
    assert_eq!(
        resolve_wait(&queued, &anything),
        None,
        "a queued prompt means the session is not done"
    );
}

// Hard-won: ce490a90: stale session errors failed healthy waits while launch notices were misattributed.
#[test]
fn a_launch_failure_fails_the_wait_but_an_unrelated_session_error_does_not() {
    let mut launch_failed = idle(None);
    launch_failed.launch_failed = true;
    launch_failed.launch_error =
        Some("worker bootstrap failed: Connection closed by 10.0.0.1 port 22".into());
    let decision = resolve_wait(&launch_failed, &WaitRequest::default()).unwrap();
    assert_eq!(
        decision.outcome,
        WaitOutcome::Error,
        "nothing will finish a turn on a session that never launched"
    );
    assert_eq!(
        decision.message.as_deref(),
        Some("worker bootstrap failed: Connection closed by 10.0.0.1 port 22"),
        "the wait reports why the launch failed, not a bare sentence"
    );

    // A launch failure with no recorded reason still fails, with the
    // fixed sentence as a fallback.
    let mut launch_failed_bare = idle(None);
    launch_failed_bare.launch_failed = true;
    assert_eq!(
        resolve_wait(&launch_failed_bare, &WaitRequest::default())
            .unwrap()
            .message
            .as_deref(),
        Some("the session failed to launch")
    );

    let failed_start = WaitObservation {
        start_status: Some(StartStatus::Failed {
            message: "the profile has no home".into(),
        }),
        ..idle(None)
    };
    let decision = resolve_wait(&failed_start, &WaitRequest::default()).unwrap();
    assert_eq!(decision.outcome, WaitOutcome::Error);
    assert_eq!(decision.message.as_deref(), Some("the profile has no home"));

    let durable_failure = WaitObservation {
        lifecycle: Some(ViewerLifecycleCategory::Failed),
        ..idle(None)
    };
    let decision = resolve_wait(&durable_failure, &WaitRequest::default()).unwrap();
    assert_eq!(decision.outcome, WaitOutcome::Error);
    assert_eq!(
        decision.message.as_deref(),
        Some("the session is in a failed state")
    );

    // The session carries an error from some earlier action. The turn the
    // caller named is running fine, so the wait keeps waiting.
    let running = WaitObservation {
        execution: MaterializedExecutionState::Running { started_at_ms: 1 },
        active_turn: Some(MaterializedTurn {
            command_id: "prompt-12".into(),
            accepted_ordinal: Some(12),
            turn_start_position: 13,
            started_at_ms: 1,
            steered_into: None,
        }),
        ..idle(Some(completed(10, "end_turn")))
    };
    assert_eq!(
        resolve_wait(
            &running,
            &WaitRequest {
                return_on_input: false,
                turn_id: Some(12),
                timeout_secs: None,
            }
        ),
        None,
        "a stale session error must not report a running turn as failed"
    );
}

// Hard-won: f461e518: an accepted close could fail later without informing its caller.
#[test]
fn a_wait_follows_a_close_and_reports_one_that_did_not_finish() {
    let request = WaitRequest::default();

    // The close owns the session. Without this the wait would answer
    // "stopped" while the close was still running, and never see how it ended.
    let running_close = WaitObservation {
        closing: true,
        lifecycle: Some(ViewerLifecycleCategory::Suspending),
        ..idle(Some(completed(10, "end_turn")))
    };
    assert_eq!(resolve_wait(&running_close, &request), None);

    // It ended and the session is alive again, so it failed. The reason the
    // close recorded is what the wait has to report: the request that asked
    // for the close was answered when it was admitted.
    let failed_close = WaitObservation {
        close_failure: Some(
            "the suspension did not finish: the checkpoint could not be written".into(),
        ),
        lifecycle: Some(ViewerLifecycleCategory::Live),
        ..idle(Some(completed(10, "end_turn")))
    };
    let decision = resolve_wait(&failed_close, &request).unwrap();
    assert_eq!(decision.outcome, WaitOutcome::Error);
    assert_eq!(
        decision.message.as_deref(),
        Some("the suspension did not finish: the checkpoint could not be written"),
        "reporting the finished turn instead would call a failed close a success"
    );

    // A close that reached its destination still ends the wait as stopped.
    let finished_close = WaitObservation {
        lifecycle: Some(ViewerLifecycleCategory::Suspended),
        ..idle(Some(completed(10, "end_turn")))
    };
    assert_eq!(
        resolve_wait(&finished_close, &request).unwrap().outcome,
        WaitOutcome::Stopped
    );

    // A close that left the session dead reports its recorded reason rather
    // than only that the session failed.
    let dead = WaitObservation {
        lifecycle: Some(ViewerLifecycleCategory::Failed),
        launch_error: Some("close failed and left the session without a live worker".into()),
        ..idle(None)
    };
    assert_eq!(
        resolve_wait(&dead, &request).unwrap().message.as_deref(),
        Some("close failed and left the session without a live worker")
    );
}

// Hard-won: ce490a90: launch notices were matched by notice ID instead of session ID.
#[test]
fn a_launch_failure_for_another_session_is_not_this_session_s() {
    let (config, state) = sample_config_state();
    let mut snapshot = ViewerSnapshot::from_config_state(&config, &state, 1);
    snapshot.sessions[0].lifecycle = ViewerLifecycleCategory::Failed;
    let session_id = snapshot.sessions[0].id.clone();
    snapshot.launch_failures = vec![super::super::ViewerLaunchFailure {
        id: format!("{}-4", std::process::id()),
        workspace_id: snapshot.sessions[0].workspace_id.clone(),
        session_id: Some("some-other-session".to_owned()),
        error: Some("worker bootstrap failed".to_owned()),
    }];

    let observation = build_observation(&snapshot, &snapshot.sessions[0], None, None, None);
    assert!(
        !observation.launch_failed,
        "another session's failed launch says nothing about this one"
    );

    snapshot.launch_failures[0].session_id = Some(session_id);
    let observation = build_observation(&snapshot, &snapshot.sessions[0], None, None, None);
    assert!(observation.launch_failed);
}

// Hard-won: be5abcca: failed launches returned no actionable reason.
#[test]
fn api_session_exposes_a_launch_failure_reason_only_when_the_session_errored() {
    let (config, mut state) = sample_config_state();

    // A running session that carries an internal error still only flags it;
    // it never puts the raw text on the wire.
    let snapshot = ViewerSnapshot::from_config_state(&config, &state, 1);
    let running = ApiSession::from(&snapshot.sessions[0]);
    assert!(
        running.has_error,
        "the running session still flags an error"
    );
    assert_eq!(
        running.error, None,
        "a running session does not expose raw error text"
    );
    assert!(
        serde_json::to_value(&running)
            .unwrap()
            .get("error")
            .is_none(),
        "the error field is omitted when there is nothing to show"
    );

    // Once the same session has failed to launch, it carries its reason so
    // a client sees why instead of a bare state.
    state.sessions.get_mut("session-1").unwrap().state = mj_core::state::SessionState::Error;
    let snapshot = ViewerSnapshot::from_config_state(&config, &state, 1);
    let failed = ApiSession::from(&snapshot.sessions[0]);
    assert_eq!(
        failed.error.as_deref(),
        Some("secret-token at /highly/secret/codex"),
        "a failed launch surfaces its recorded reason"
    );
    assert_eq!(
        serde_json::to_value(&failed).unwrap()["error"],
        "secret-token at /highly/secret/codex"
    );
}

// Hard-won: ce490a90: unusable workers appeared as unexplained wait timeouts.
#[test]
fn relay_health_names_each_way_the_live_view_can_be_unusable() {
    use mj_client::session::{ManagedSessionView, ViewError};

    let connected = ManagedSessionView {
        attention: Default::default(),
        connected: true,
        connection_generation: 1,
        ..ManagedSessionView::default()
    };
    assert_eq!(
        RelayHealth::from(&connected),
        RelayHealth {
            state: RelayState::Connected,
            detail: None,
        }
    );
    assert_eq!(
        RelayHealth::from(&ManagedSessionView::default()).state,
        RelayState::Disconnected,
        "not yet attached is not the same as a failure"
    );

    for (error, expected) in [
        (
            ViewError::Unreachable("ssh: connection refused".into()),
            RelayState::Unreachable,
        ),
        (
            ViewError::TargetMissing("container gone".into()),
            RelayState::TargetMissing,
        ),
        (
            ViewError::ProjectionIntegrity("digest mismatch".into()),
            RelayState::ProjectionIntegrity,
        ),
    ] {
        let detail = error.detail().to_owned();
        // Connected plus an error is what a relay that dropped mid-turn
        // looks like; the error is the thing the caller needs.
        let view = ManagedSessionView {
            attention: Default::default(),
            connected: true,
            connection_generation: 1,
            error: Some(error),
            ..ManagedSessionView::default()
        };
        assert_eq!(
            RelayHealth::from(&view),
            RelayHealth {
                state: expected,
                detail: Some(detail),
            }
        );
    }
}

// Hard-won: #1544: normal EOF on shutdown could publish a truncated gzip download.
#[tokio::test]
async fn the_file_route_serves_files_and_zipped_directories_with_the_path_they_resolved_to() {
    use mj_checkpoint::archive::{FetchMode, FetchedKind, FetchedPath};
    let fetch = |kind, path: &str, bytes: &[u8]| {
        let backend = Arc::new(FakeBackend {
            file: Some(
                FetchedPath::from_reader(
                    kind,
                    path.to_owned(),
                    bytes,
                    tempfile::tempfile().unwrap(),
                )
                .unwrap(),
            ),
            ..FakeBackend::default()
        });
        let (app, _actions, _snapshot_tx, _bundles) = api_app(backend.clone(), |_| {});
        (app, backend)
    };
    let get = |app: axum::Router, path: &str| {
        let uri = format!(
            "/api/v1/sessions/session-1/files?path={}",
            url::form_urlencoded::byte_serialize(path.as_bytes()).collect::<String>()
        );
        async move {
            app.oneshot(bearer(Request::get(uri)).body(Body::empty()).unwrap())
                .await
                .unwrap()
        }
    };

    let (app, backend) = fetch(FetchedKind::File, "/workspace/app/README.md", b"file bytes");
    let response = get(app.clone(), "README.md").await;
    assert_eq!(response.status(), StatusCode::OK);
    assert_eq!(
        response.headers().get(CONTENT_TYPE).unwrap(),
        "application/octet-stream"
    );
    assert_eq!(response.headers()[axum::http::header::CONTENT_LENGTH], "10");
    assert_eq!(
        decode_fetched_path(response.headers()[FETCHED_PATH_HEADER].as_bytes()).as_deref(),
        Some("/workspace/app/README.md")
    );
    let body = response.into_body().collect().await.unwrap().to_bytes();
    assert_eq!(body.as_ref(), b"file bytes");

    // Incompressible input keeps the gzip encoder from reading the whole
    // artifact before emitting its first frame.
    let mut noise = 0x2545_f491_4f6c_dd1du64;
    let payload: Vec<_> = (0..256 * 1024)
        .map(|_| {
            noise ^= noise << 13;
            noise ^= noise >> 7;
            noise ^= noise << 17;
            noise as u8
        })
        .collect();
    let (large_app, _) = fetch(FetchedKind::File, "/tmp/large.bin", &payload);
    let response = get(large_app, "/tmp/large.bin").await;
    assert_eq!(
        response.headers()[axum::http::header::CONTENT_LENGTH],
        payload.len().to_string()
    );
    let body = response.into_body().collect().await.unwrap().to_bytes();
    assert_eq!(body.as_ref(), payload);

    // A slow download must release the server on shutdown, not retain its
    // remaining payload or keep daemon replacement waiting for a consumer.
    let shutdown = tokio_util::sync::CancellationToken::new();
    let streaming_backend = Arc::new(FakeBackend {
        file: Some(
            FetchedPath::from_reader(
                FetchedKind::File,
                "/tmp/large.bin".into(),
                payload.as_slice(),
                tempfile::tempfile().unwrap(),
            )
            .unwrap(),
        ),
        shutdown: shutdown.clone(),
        ..FakeBackend::default()
    });
    let (stream_app, ..) = api_app(streaming_backend, |_| {});
    let response = stream_app
        .oneshot(
            bearer(
                Request::get("/api/v1/sessions/session-1/files?path=/tmp/large.bin")
                    .header(axum::http::header::ACCEPT_ENCODING, "gzip"),
            )
            .body(Body::empty())
            .unwrap(),
        )
        .await
        .unwrap();
    assert_eq!(
        response.headers()[axum::http::header::CONTENT_ENCODING],
        "gzip"
    );
    assert!(
        !response
            .headers()
            .contains_key(axum::http::header::CONTENT_LENGTH)
    );
    let mut body = response.into_body().into_data_stream();
    use futures::StreamExt as _;
    let first = body.next().await.unwrap().unwrap();
    assert!(first.len() < payload.len());
    shutdown.cancel();
    let failed = tokio::time::timeout(Duration::from_secs(10), async {
        while let Some(frame) = body.next().await {
            if frame.is_err() {
                return true;
            }
        }
        false
    })
    .await
    .unwrap();
    assert!(
        failed,
        "shutdown must fail a gzip body, not finish a partial download normally"
    );

    // Manual restart has no upgrade gate closure. An interrupted preparation
    // still tells a CLI GET that it is safe to reconnect and repeat the read.
    let shutdown = tokio_util::sync::CancellationToken::new();
    let pending_backend = Arc::new(FakeBackend {
        file_pending: true,
        shutdown: shutdown.clone(),
        ..FakeBackend::default()
    });
    let (pending_app, ..) = api_app(pending_backend, |_| {});
    shutdown.cancel();
    let response = get(pending_app.clone(), "/tmp/large.bin").await;
    assert_eq!(response.status(), StatusCode::SERVICE_UNAVAILABLE);
    let body = response.into_body().collect().await.unwrap().to_bytes();
    let failure: serde_json::Value = serde_json::from_slice(&body).unwrap();
    assert_eq!(failure["code"], DAEMON_HANDOFF_CODE);
    let probe = pending_app
        .oneshot(
            Request::get("/api/v1/sessions")
                .body(Body::empty())
                .unwrap(),
        )
        .await
        .unwrap();
    assert_eq!(probe.status(), StatusCode::SERVICE_UNAVAILABLE);
    assert_eq!(
        probe.headers()[crate::server::UPGRADE_HEADER],
        "pending",
        "fresh unauthenticated probes must not identify a shutting-down daemon as healthy"
    );

    // A `..` names a sibling repository in a multi-repo bundle, and an
    // absolute path names a report directory or scratch outside the agent's
    // directory. Only the daemon and the target know what each may reach, so
    // both are passed on rather than refused here (#1079, #1327).
    for path in ["../lib/README.md", "/workspace/.mj-agents/c1/report.md"] {
        assert_eq!(get(app.clone(), path).await.status(), StatusCode::OK);
    }
    assert_eq!(get(app.clone(), "").await.status(), StatusCode::BAD_REQUEST);
    assert_eq!(
        backend.file_paths.lock().unwrap().as_slice(),
        [
            (PathBuf::from("README.md"), FetchMode::Content),
            (PathBuf::from("../lib/README.md"), FetchMode::Content),
            (
                PathBuf::from("/workspace/.mj-agents/c1/report.md"),
                FetchMode::Content
            ),
        ],
        "an empty path is not sent to the backend"
    );

    // `list=true` asks the target for a listing, which answers JSON.
    let (app, backend) = fetch(FetchedKind::Listing, "/tmp/probes", b"{}");
    let response = app
        .oneshot(
            bearer(Request::get(
                "/api/v1/sessions/session-1/files?path=/tmp/probes&list=true",
            ))
            .body(Body::empty())
            .unwrap(),
        )
        .await
        .unwrap();
    assert_eq!(
        response.headers().get(CONTENT_TYPE).unwrap(),
        "application/json"
    );
    assert_eq!(
        backend.file_paths.lock().unwrap().as_slice(),
        [(PathBuf::from("/tmp/probes"), FetchMode::Listing)]
    );

    // A directory arrives as a zip archive. The resolved path is not header
    // text as it stands, so it travels encoded and decodes to what it was.
    let resolved = "/tmp/rust veto/é&x=1%2F";
    let (app, _backend) = fetch(FetchedKind::Directory, resolved, b"PK zip");
    let response = get(app, "/tmp/rust veto").await;
    assert_eq!(response.status(), StatusCode::OK);
    assert_eq!(
        response.headers().get(CONTENT_TYPE).unwrap(),
        "application/zip"
    );
    assert_eq!(
        decode_fetched_path(response.headers()[FETCHED_PATH_HEADER].as_bytes()).as_deref(),
        Some(resolved)
    );
}

#[tokio::test]
async fn diff_route_preserves_repeated_paths_and_export_serves_patch_bytes_with_a_notice() {
    let backend = Arc::new(FakeBackend {
        diff: Some(r#"{"diff":"+new\n","base":"aaaa","head":"bbbb","tracked_files":[{"path":"tracked","insertions":1,"deletions":0,"binary":false}],"untracked_files":["new.txt"],"untracked_total":1}"#.into()),
        patch: Some(ExportPatch {
            bytes: b"diff --git a/f b/f\n+caf\xe9 \xff\n".to_vec(),
            notice: Some("relative to saved HEAD\r\nx-injected: 1 \u{e9}".into()),
        }),
        ..FakeBackend::default()
    });
    let (app, _actions, _snapshot_tx, _bundles) = api_app(backend.clone(), |_| {});
    let response = app.clone()
        .oneshot(
            bearer(Request::get("/api/v1/sessions/session-1/diff?base=HEAD%5E&json=true&path=-literal&path=src%2Ffile+%26+notes&path="))
                .body(Body::empty())
                .unwrap(),
        )
        .await.unwrap();
    assert_eq!(response.status(), StatusCode::OK);
    let body = json_body(response).await;
    assert_eq!(body["tracked_files"][0]["path"], "tracked");
    assert_eq!(body["untracked_files"][0], "new.txt");
    assert_eq!(body["untracked_total"], 1);

    let response = app
        .oneshot(
            bearer(Request::post("/api/v1/sessions/session-1/export"))
                .header(CONTENT_TYPE, "application/json")
                .body(Body::from(r#"{"kind":"patch"}"#))
                .unwrap(),
        )
        .await
        .unwrap();
    assert_eq!(response.status(), StatusCode::OK);
    assert_eq!(response.headers()[CONTENT_TYPE], "text/x-diff");
    assert_eq!(
        response.headers()[EXPORT_NOTICE_HEADER],
        "relative to saved HEAD??x-injected: 1 ?"
    );
    assert!(response.headers().get("x-injected").is_none());
    let bytes = axum::body::to_bytes(response.into_body(), usize::MAX)
        .await
        .unwrap();
    assert_eq!(&bytes[..], b"diff --git a/f b/f\n+caf\xe9 \xff\n");
    assert_eq!(
        backend.patch_requests.lock().unwrap().as_slice(),
        ["session-1"]
    );
    assert_eq!(
        backend.diff_options.lock().unwrap().as_slice(),
        [DiffOptions {
            base: Some("HEAD^".into()),
            json: true,
            paths: vec!["-literal".into(), "src/file & notes".into(), String::new()],
        }]
    );
}

#[tokio::test]
async fn shutdown_interrupts_a_patch_export_and_drops_its_work() {
    let dropped = Arc::new(std::sync::atomic::AtomicBool::new(false));
    let shutdown = tokio_util::sync::CancellationToken::new();
    let backend = Arc::new(FakeBackend {
        patch_pending: Some(dropped.clone()),
        shutdown: shutdown.clone(),
        ..FakeBackend::default()
    });
    let (app, ..) = api_app(backend.clone(), |_| {});
    let export = mj_core::runtime::spawn(
        app.oneshot(
            bearer(Request::post("/api/v1/sessions/session-1/export"))
                .header(CONTENT_TYPE, "application/json")
                .body(Body::from(r#"{"kind":"patch"}"#))
                .unwrap(),
        ),
    );
    while backend.patch_requests.lock().unwrap().is_empty() {
        tokio::time::sleep(Duration::from_millis(5)).await;
    }
    assert!(!dropped.load(std::sync::atomic::Ordering::Acquire));
    shutdown.cancel();
    let response = export.await.unwrap().unwrap();
    assert_eq!(response.status(), StatusCode::SERVICE_UNAVAILABLE);
    let body = response.into_body().collect().await.unwrap().to_bytes();
    let failure: serde_json::Value = serde_json::from_slice(&body).unwrap();
    assert_eq!(failure["code"], DAEMON_HANDOFF_CODE);
    assert!(
        dropped.load(std::sync::atomic::Ordering::Acquire),
        "the export's work must be dropped, not left running"
    );
}

#[tokio::test]
async fn shutdown_interrupts_a_bundle_export_and_drops_its_work() {
    let dropped = Arc::new(std::sync::atomic::AtomicBool::new(false));
    let shutdown = tokio_util::sync::CancellationToken::new();
    let backend = Arc::new(FakeBackend {
        bundle_pending: Some(dropped.clone()),
        shutdown: shutdown.clone(),
        ..FakeBackend::default()
    });
    let (app, ..) = api_app(backend.clone(), |_| {});
    let export = mj_core::runtime::spawn(
        app.oneshot(
            bearer(Request::post("/api/v1/sessions/session-1/export"))
                .header(CONTENT_TYPE, "application/json")
                .body(Body::from(r#"{"kind":"bundle"}"#))
                .unwrap(),
        ),
    );
    while backend.bundle_requests.lock().unwrap().is_empty() {
        tokio::time::sleep(Duration::from_millis(5)).await;
    }
    assert!(!dropped.load(std::sync::atomic::Ordering::Acquire));
    shutdown.cancel();
    let response = export.await.unwrap().unwrap();
    assert_eq!(response.status(), StatusCode::SERVICE_UNAVAILABLE);
    let body = response.into_body().collect().await.unwrap().to_bytes();
    let failure: serde_json::Value = serde_json::from_slice(&body).unwrap();
    assert_eq!(failure["code"], DAEMON_HANDOFF_CODE);
    assert!(
        dropped.load(std::sync::atomic::Ordering::Acquire),
        "the export's work must be dropped, not left running"
    );
}

#[tokio::test]
async fn an_empty_bundle_is_refused_rather_than_served_as_an_empty_file() {
    let (app, _actions, _snapshot_tx, _bundles) = api_app(Arc::new(FakeBackend::default()), |_| {});
    let response = app
        .oneshot(
            bearer(Request::post("/api/v1/sessions/session-1/export"))
                .header(CONTENT_TYPE, "application/json")
                .body(Body::from(r#"{"kind":"bundle"}"#))
                .unwrap(),
        )
        .await
        .unwrap();
    assert_eq!(response.status(), StatusCode::CONFLICT);
    assert_eq!(
        json_body(response).await["error"],
        "no commits beyond the session base"
    );

    let (app, _actions, _snapshot_tx, _bundles) = api_app(
        Arc::new(FakeBackend {
            bundle_fails: true,
            ..FakeBackend::default()
        }),
        |_| {},
    );
    let response = app
        .oneshot(
            bearer(Request::post("/api/v1/sessions/session-1/export"))
                .header(CONTENT_TYPE, "application/json")
                .body(Body::from(r#"{"kind":"bundle"}"#))
                .unwrap(),
        )
        .await
        .unwrap();
    assert_eq!(response.status(), StatusCode::INTERNAL_SERVER_ERROR);
    assert_eq!(
        json_body(response).await["error"],
        "checkpoint storage failed"
    );
}

fn permission_request() -> mj_core::elicitation::ElicitationRequest {
    let mut request = input_request();
    request.tool_permission = Some(mj_core::elicitation::ToolPermissionForm {
        skip: true,
        tool_call_id: Some("call-1".into()),
    });
    request
}

fn input_request() -> mj_core::elicitation::ElicitationRequest {
    mj_core::elicitation::ElicitationRequest::from_acp_params("question-1", serde_json::json!({
        "sessionId": "session-1", "mode": "form", "message": "Choose a name", "requestedSchema": {
            "type": "object", "required": ["name"], "properties": {"name": {"type": "string"}}
        }
    })).unwrap()
}

#[tokio::test]
async fn file_upload_accepts_large_binary_bodies_and_rejects_unsafe_paths_and_limits() {
    let backend = Arc::new(FakeBackend::default());
    let (app, _actions, snapshots, _bundles) = api_app(backend.clone(), |snapshot| {
        snapshot.sessions[0].is_idle = true;
        snapshot.sessions[0].lifecycle = ViewerLifecycleCategory::Live;
    });
    let payload: Vec<u8> = (0..3 * 1024 * 1024).map(|i| (i % 251) as u8).collect();
    let response = app
        .clone()
        .oneshot(
            bearer(Request::put(
                "/api/v1/sessions/session-1/files?path=input/data.bin&overwrite=true",
            ))
            .body(Body::from(payload.clone()))
            .unwrap(),
        )
        .await
        .unwrap();
    assert_eq!(response.status(), StatusCode::OK);
    assert_eq!(json_body(response).await["bytes"], payload.len());
    assert_eq!(
        backend.file_writes.lock().unwrap()[0],
        (PathBuf::from("input/data.bin"), payload, true)
    );
    // As with reads, how far `..` may climb depends on the session's layout, so
    // only an absolute or empty path is refused here (#1079).
    for path in ["/absolute", ""] {
        let response = app
            .clone()
            .oneshot(
                bearer(Request::put(format!(
                    "/api/v1/sessions/session-1/files?path={path}"
                )))
                .body(Body::from("bad"))
                .unwrap(),
            )
            .await
            .unwrap();
        assert_eq!(response.status(), StatusCode::BAD_REQUEST);
    }
    // Invalid Content-Length header is rejected with 400.
    let response = app
        .clone()
        .oneshot(
            bearer(Request::put("/api/v1/sessions/session-1/files?path=badlen"))
                .header(axum::http::header::CONTENT_LENGTH, "not-a-number")
                .body(Body::from("bad"))
                .unwrap(),
        )
        .await
        .unwrap();
    assert_eq!(response.status(), StatusCode::BAD_REQUEST);
    // Payloads over 16 MiB are streamed without a 413 cap (#1613).
    let over_16mib = mj_checkpoint::archive::MAX_SESSION_FILE_BYTES as usize + 1;
    let response = app
        .clone()
        .oneshot(
            bearer(Request::put("/api/v1/sessions/session-1/files?path=large"))
                .header(axum::http::header::CONTENT_LENGTH, over_16mib.to_string())
                .body(Body::from(vec![0; over_16mib]))
                .unwrap(),
        )
        .await
        .unwrap();
    assert_eq!(response.status(), StatusCode::OK);
    assert_eq!(json_body(response).await["bytes"], over_16mib);
    snapshots.send_modify(|s| s.sessions[0].is_idle = false);
    let response = app
        .oneshot(
            bearer(Request::put("/api/v1/sessions/session-1/files?path=busy"))
                .body(Body::from("bad"))
                .unwrap(),
        )
        .await
        .unwrap();
    assert_eq!(response.status(), StatusCode::CONFLICT);
    assert_eq!(backend.file_writes.lock().unwrap().len(), 2);
}

#[cfg(target_os = "linux")]
fn current_vm_rss_kib() -> Option<u64> {
    let status = std::fs::read_to_string("/proc/self/status").ok()?;
    for line in status.lines() {
        if let Some(rest) = line.strip_prefix("VmRSS:") {
            return rest.split_whitespace().next()?.parse::<u64>().ok();
        }
    }
    None
}

// Hard-won: #1613: PUT /api/v1/sessions/{id}/files must stream files > 16 MiB end-to-end with bounded memory and reject mid-stream errors without publishing.
#[tokio::test]
async fn streaming_file_upload_handles_200_mib_bounded_rss_and_truncation_safety() {
    use sha2::{Digest as _, Sha256};
    use std::io::Read as _;

    let workspace = tempfile::tempdir().unwrap();
    #[cfg(target_os = "linux")]
    {
        // VmRSS measures the whole process, including any other tests running in it.
        const CHILD: &str = "MJ_TEST_STREAMING_UPLOAD_RSS_CHILD";
        if std::env::var_os(CHILD).is_none() {
            use mj_targets::test_isolation::{IsolatedTest, test_name};
            IsolatedTest::new(test_name(
                module_path!(),
                "streaming_file_upload_handles_200_mib_bounded_rss_and_truncation_safety",
            ))
            .env(CHILD, "1")
            .isolated_store(workspace.path())
            .run();
            return;
        }
    }
    let backend = Arc::new(FakeBackend {
        file_write_root: Some(workspace.path().to_path_buf()),
        ..FakeBackend::default()
    });
    let (app, _actions, _snapshots, _bundles) = api_app(backend, |s| {
        s.sessions[0].is_idle = true;
    });

    // 1. Stream 200 MiB on the fly (never allocating 200 MiB in RAM) and verify
    //    exact byte count, SHA-256, and bounded process RSS.
    const TOTAL_BYTES: u64 = 200 * 1024 * 1024;
    const CHUNK_SIZE: usize = 64 * 1024;
    let total_chunks = (TOTAL_BYTES as usize) / CHUNK_SIZE;
    let expected_hash = Arc::new(std::sync::Mutex::new(Sha256::new()));
    let expected_hash_stream = expected_hash.clone();
    let stream = futures::stream::iter((0..total_chunks).map(move |idx| {
        let mut buf = vec![0u8; CHUNK_SIZE];
        let byte = ((idx * 31) % 251) as u8;
        buf.fill(byte);
        expected_hash_stream.lock().unwrap().update(&buf);
        Ok::<axum::body::Bytes, std::io::Error>(axum::body::Bytes::from(buf))
    }));

    #[cfg(target_os = "linux")]
    let rss_before = current_vm_rss_kib();

    let response = app
        .clone()
        .oneshot(
            bearer(Request::put(
                "/api/v1/sessions/session-1/files?path=big/200mib.bin",
            ))
            .header(axum::http::header::CONTENT_LENGTH, TOTAL_BYTES.to_string())
            .body(Body::from_stream(stream))
            .unwrap(),
        )
        .await
        .unwrap();
    assert_eq!(response.status(), StatusCode::OK);
    let body = json_body(response).await;
    assert_eq!(body["bytes"], TOTAL_BYTES);

    #[cfg(target_os = "linux")]
    if let (Some(before), Some(after)) = (rss_before, current_vm_rss_kib()) {
        let delta_mib = after.saturating_sub(before) / 1024;
        eprintln!(
            "200 MiB streaming upload VmRSS: before={before} KiB, after={after} KiB, delta={delta_mib} MiB"
        );
        assert!(
            delta_mib < 64,
            "200 MiB streaming upload grew VmRSS by {delta_mib} MiB (before={before} KiB, after={after} KiB)"
        );
    }

    let dest = workspace.path().join("big/200mib.bin");
    assert_eq!(std::fs::metadata(&dest).unwrap().len(), TOTAL_BYTES);
    let mut actual_hash = Sha256::new();
    let mut file = std::fs::File::open(&dest).unwrap();
    let mut buf = vec![0u8; 64 * 1024];
    loop {
        let n = file.read(&mut buf).unwrap();
        if n == 0 {
            break;
        }
        actual_hash.update(&buf[..n]);
    }
    let expected_digest = expected_hash.lock().unwrap().clone().finalize();
    assert_eq!(actual_hash.finalize(), expected_digest);

    // 2. Chunked upload (no Content-Length) > 64 KiB (pipe buffer boundary).
    let chunked_stream = futures::stream::iter((0..4).map(|idx| {
        Ok::<axum::body::Bytes, std::io::Error>(axum::body::Bytes::from(vec![
            (idx + 1) as u8;
            64 * 1024
        ]))
    }));
    let response = app
        .clone()
        .oneshot(
            bearer(Request::put(
                "/api/v1/sessions/session-1/files?path=chunked.bin",
            ))
            .body(Body::from_stream(chunked_stream))
            .unwrap(),
        )
        .await
        .unwrap();
    assert_eq!(response.status(), StatusCode::OK);
    assert_eq!(json_body(response).await["bytes"], 256 * 1024);
    assert_eq!(
        std::fs::metadata(workspace.path().join("chunked.bin"))
            .unwrap()
            .len(),
        256 * 1024
    );

    // 3. Mid-stream body error (both with Content-Length and chunked) must NOT
    //    publish a partial file or leave a `.tmp` file behind.
    for (name, with_len) in [("err-len.bin", true), ("err-chunked.bin", false)] {
        let err_stream = futures::stream::iter(vec![
            Ok::<axum::body::Bytes, std::io::Error>(axum::body::Bytes::from(vec![0xaa; 64 * 1024])),
            Err(std::io::Error::new(
                std::io::ErrorKind::BrokenPipe,
                "simulated mid-stream disconnect",
            )),
        ]);
        let mut req = bearer(Request::put(format!(
            "/api/v1/sessions/session-1/files?path={name}"
        )));
        if with_len {
            req = req.header(axum::http::header::CONTENT_LENGTH, (128 * 1024).to_string());
        }
        let response = app
            .clone()
            .oneshot(req.body(Body::from_stream(err_stream)).unwrap())
            .await
            .unwrap();
        assert!(!response.status().is_success(), "{name}");
        assert!(!workspace.path().join(name).exists(), "{name}");
    }
    for entry in std::fs::read_dir(workspace.path()).unwrap() {
        let name = entry.unwrap().file_name().to_string_lossy().into_owned();
        assert!(!name.ends_with(".tmp"), "leftover temp file: {name}");
    }

    // 4. Overwrite=false vs overwrite=true and symlink refusal on the streaming path.
    let response = app
        .clone()
        .oneshot(
            bearer(Request::put(
                "/api/v1/sessions/session-1/files?path=chunked.bin",
            ))
            .body(Body::from("nope"))
            .unwrap(),
        )
        .await
        .unwrap();
    assert_eq!(response.status(), StatusCode::CONFLICT);
    let response = app
        .clone()
        .oneshot(
            bearer(Request::put(
                "/api/v1/sessions/session-1/files?path=chunked.bin&overwrite=true",
            ))
            .body(Body::from("replaced"))
            .unwrap(),
        )
        .await
        .unwrap();
    assert_eq!(response.status(), StatusCode::OK);
    assert_eq!(
        std::fs::read(workspace.path().join("chunked.bin")).unwrap(),
        b"replaced"
    );
    #[cfg(unix)]
    {
        std::os::unix::fs::symlink(
            workspace.path().join("chunked.bin"),
            workspace.path().join("link.bin"),
        )
        .unwrap();
        let response = app
            .oneshot(
                bearer(Request::put(
                    "/api/v1/sessions/session-1/files?path=link.bin&overwrite=true",
                ))
                .body(Body::from("escape"))
                .unwrap(),
            )
            .await
            .unwrap();
        assert_eq!(response.status(), StatusCode::CONFLICT);
        assert_eq!(
            std::fs::read(workspace.path().join("chunked.bin")).unwrap(),
            b"replaced"
        );
    }
}

#[tokio::test]
async fn paused_streaming_upload_unblocks_on_early_reject_and_abort() {
    use futures::StreamExt as _;

    // 1. Paused body + early rejection (existing destination without overwrite)
    //    must answer 409 immediately instead of waiting for more body bytes.
    let workspace = tempfile::tempdir().unwrap();
    std::fs::write(workspace.path().join("exists.bin"), b"keep").unwrap();
    let backend = Arc::new(FakeBackend {
        file_write_root: Some(workspace.path().to_path_buf()),
        ..FakeBackend::default()
    });
    let (app, _actions, _snapshots, _bundles) = api_app(backend, |s| {
        s.sessions[0].is_idle = true;
    });
    let paused_stream = futures::stream::pending::<Result<axum::body::Bytes, std::io::Error>>();
    let response = tokio::time::timeout(
        Duration::from_secs(5),
        app.oneshot(
            bearer(Request::put(
                "/api/v1/sessions/session-1/files?path=exists.bin",
            ))
            .body(Body::from_stream(paused_stream))
            .unwrap(),
        ),
    )
    .await
    .expect("early reject must not wait for paused upload body")
    .unwrap();
    assert_eq!(response.status(), StatusCode::CONFLICT);
    assert_eq!(
        std::fs::read(workspace.path().join("exists.bin")).unwrap(),
        b"keep"
    );

    // 2. Client sends one chunk then pauses while the backend's workspace
    //    barrier fails and aborts the upload body; the blocked reader thread
    //    must wake immediately instead of wedging `transfer.await`.
    let backend = Arc::new(FakeBackend {
        abort_upload_after_read_starts: true,
        ..FakeBackend::default()
    });
    let (app, _actions, _snapshots, _bundles) = api_app(backend, |s| {
        s.sessions[0].is_idle = true;
    });
    let stalled_after_first = futures::stream::once(async {
        Ok::<axum::body::Bytes, std::io::Error>(axum::body::Bytes::from_static(b"partial"))
    })
    .chain(futures::stream::pending());
    let response = tokio::time::timeout(
        Duration::from_secs(5),
        app.oneshot(
            bearer(Request::put(
                "/api/v1/sessions/session-1/files?path=stalled.bin",
            ))
            .body(Body::from_stream(stalled_after_first))
            .unwrap(),
        ),
    )
    .await
    .expect("aborted upload must unblock paused reader and finish promptly")
    .unwrap();
    assert_eq!(response.status(), StatusCode::INTERNAL_SERVER_ERROR);
}

#[tokio::test]
async fn structured_inputs_are_listed_validated_and_forwarded() {
    let (app, mut actions, _snapshots, _bundles) = api_app(Arc::new(FakeBackend::default()), |s| {
        s.sessions[0].pending_elicitations = vec![input_request()]
    });
    let response = app
        .clone()
        .oneshot(
            bearer(Request::get("/api/v1/sessions/session-1/elicitations"))
                .body(Body::empty())
                .unwrap(),
        )
        .await
        .unwrap();
    assert_eq!(json_body(response).await[0]["id"], "question-1");
    let response = app
        .clone()
        .oneshot(
            bearer(Request::post(
                "/api/v1/sessions/session-1/elicitations/question-1",
            ))
            .header(CONTENT_TYPE, "application/json")
            .body(Body::from(r#"{"action":"accept","content":{}}"#))
            .unwrap(),
        )
        .await
        .unwrap();
    assert_eq!(response.status(), StatusCode::BAD_REQUEST);
    assert!(actions.try_recv().is_err());
    let response = mj_core::runtime::spawn(
        app.oneshot(
            bearer(Request::post(
                "/api/v1/sessions/session-1/elicitations/question-1",
            ))
            .header(CONTENT_TYPE, "application/json")
            .body(Body::from(
                r#"{"action":"accept","content":{"name":"example"}}"#,
            ))
            .unwrap(),
        ),
    );
    let action = actions.recv().await.unwrap();
    assert!(
        matches!(action.action, ControllerAction::RespondElicitation { elicitation_id, .. } if elicitation_id == "question-1")
    );
    action
        .reply
        .send(ActionOutcome::Accepted {
            session_id: None,
            notice: None,
        })
        .unwrap();
    assert_eq!(
        response.await.unwrap().unwrap().status(),
        StatusCode::ACCEPTED
    );
}

#[test]
fn input_aware_wait_is_opt_in_and_respects_completed_turns_and_stopping() {
    let mut observation = WaitObservation {
        pending_elicitations: vec![input_request()],
        execution: MaterializedExecutionState::Running { started_at_ms: 1 },
        activity: mj_core::activity::ActivityState::Turn {
            started_at_ms: Some(1),
            last_activity_at_ms: None,
        },
        ..Default::default()
    };
    assert!(resolve_wait(&observation, &WaitRequest::default()).is_none());
    let mut request = WaitRequest {
        return_on_input: true,
        ..Default::default()
    };
    assert_eq!(
        resolve_wait(&observation, &request).unwrap().outcome,
        WaitOutcome::InputRequired
    );
    observation.last_turn_outcome = Some(completed(5, "end_turn"));
    request.turn_id = Some(5);
    assert_eq!(
        resolve_wait(&observation, &request).unwrap().outcome,
        WaitOutcome::Finished
    );
    observation.lifecycle = Some(ViewerLifecycleCategory::Suspending);
    assert_eq!(
        resolve_wait(&observation, &request).unwrap().outcome,
        WaitOutcome::Stopped
    );
}

#[tokio::test]
async fn input_aware_wait_returns_the_form_without_needing_a_turn_summary() {
    let (app, _actions, _snapshots, _bundles) = api_app(Arc::new(FakeBackend::default()), |s| {
        s.sessions[0].pending_elicitations = vec![permission_request()]
    });
    // Hard-won: 45ec5bc42: old v1 clients reject a permission's call ID.
    for (path, field) in [
        ("/api/v1/sessions/session-1", Some("pending_elicitations")),
        ("/api/v1/sessions/session-1/elicitations", None),
    ] {
        let response = app
            .clone()
            .oneshot(bearer(Request::get(path)).body(Body::empty()).unwrap())
            .await
            .unwrap();
        assert_eq!(response.status(), StatusCode::OK);
        let body = json_body(response).await;
        let requests = field.map_or(&body, |field| &body[field]);
        assert_eq!(
            requests[0]["tool_permission"],
            serde_json::json!({"skip": true})
        );
    }
    let response = app
        .oneshot(
            bearer(Request::post("/api/v1/sessions/session-1/wait"))
                .header(CONTENT_TYPE, "application/json")
                .body(Body::from(r#"{"return_on_input":true}"#))
                .unwrap(),
        )
        .await
        .unwrap();
    assert_eq!(response.status(), StatusCode::OK);
    let body = json_body(response).await;
    assert_eq!(body["outcome"], "input_required");
    assert_eq!(body["pending_elicitations"][0]["id"], "question-1");
    assert_eq!(
        body["pending_elicitations"][0]["tool_permission"],
        serde_json::json!({"skip": true})
    );
}

/// A backend whose store holds the fixture session's workspace, which is
/// where a resume of that session must find it.
fn backend_holding_the_session_workspace() -> Arc<FakeBackend> {
    let mut workspace = FakeWorkspaces::record("default");
    workspace.id = "default".into();
    Arc::new(FakeBackend {
        workspaces: FakeWorkspaces(Mutex::new(vec![workspace])),
        ..FakeBackend::default()
    })
}

/// Make the fixture session look the way `mj suspend` leaves one: suspended, with
/// resume as the thing it can do next.
fn make_stopped(snapshot: &mut ViewerSnapshot) {
    let session = &mut snapshot.sessions[0];
    session.state = "stopped".into();
    session.lifecycle = ViewerLifecycleCategory::Suspended;
    session.has_checkpoint = true;
    session.capabilities.resume = true;
    session.capabilities.prompt = false;
    session.incompatible_resume_targets = Arc::from([]);
    session.compatible_resume_targets = vec!["podman".into(), "raw".into()].into();
}

// Hard-won: 94d7 resume: an intact failed environment needs no checkpoint to repair.
#[tokio::test]
async fn resume_response_waits_until_a_stale_stopped_snapshot_shows_the_operation() {
    for source in ["checkpoint", "retained environment", "failed launch"] {
        let (app, mut actions, snapshot_tx, _) =
            api_app(backend_holding_the_session_workspace(), |snapshot| {
                make_stopped(snapshot);
                if source == "retained environment" {
                    let session = &mut snapshot.sessions[0];
                    session.state = "error".into();
                    session.lifecycle = ViewerLifecycleCategory::Failed;
                    session.has_checkpoint = false;
                    session.retained_target = true;
                } else if source == "failed launch" {
                    let (config, mut state) = sample_config_state();
                    let record = state.sessions.get_mut("session-1").unwrap();
                    record.state = mj_core::state::SessionState::Error;
                    record.native_session_id = None;
                    record.last_error = Some("worker bootstrap failed".into());
                    *snapshot = ViewerSnapshot::from_config_state(&config, &state, 1);
                    assert!(snapshot.sessions[0].failed_launch_retry);
                }
            });
        let mut response = mj_core::runtime::spawn(
            app.oneshot(
                bearer(Request::post("/api/v1/sessions/session-1/resume"))
                    .body(Body::empty())
                    .unwrap(),
            ),
        );

        let request = actions.recv().await.unwrap();
        assert!(matches!(request.action, ControllerAction::Resume { .. }));
        request
            .reply
            .send(ActionOutcome::Accepted {
                session_id: None,
                notice: None,
            })
            .unwrap();
        tokio::task::yield_now().await;
        assert!(
            !response.is_finished(),
            "the accepted resume must not answer while the snapshot still says suspended"
        );

        snapshot_tx.send_modify(|snapshot| {
            let session = &mut snapshot.sessions[0];
            session.operation = Some(Box::new(ViewerOperation {
                id: "resume-op".into(),
                session_id: session.id.clone(),
                kind: if source == "failed launch" {
                    ViewerOperationKind::Create
                } else {
                    ViewerOperationKind::Resume
                },
                started_at_epoch_seconds: 1,
                stages: Vec::new(),
                notice: None,
                cancellable: true,
            }));
        });
        let response = tokio::time::timeout(Duration::from_secs(2), &mut response)
            .await
            .expect("operation publication releases the waiting response")
            .unwrap()
            .unwrap();
        assert_eq!(response.status(), StatusCode::ACCEPTED);
        let body = json_body(response).await;
        assert_eq!(body["session_id"], "session-1");
        assert_eq!(body["workspace_id"], "default");
        assert_eq!(body["profile_id"], "codex-1");
        assert_eq!(body["target_id"], "podman");
    }
}

#[tokio::test]
async fn resume_defers_running_and_failed_sessions_to_daemon() {
    for state in ["running", "disconnected", "error"] {
        let (app, mut actions, snapshot_tx, _) =
            api_app(backend_holding_the_session_workspace(), |snapshot| {
                let session = &mut snapshot.sessions[0];
                session.state = state.into();
                session.capabilities.resume = false;
                if state == "error" {
                    session.lifecycle = ViewerLifecycleCategory::Failed;
                    session.move_recovery = Some(Box::new(crate::server::ViewerMoveRecovery {
                        failure_notice: None,
                        oracle: None,
                        oracle_choice: None,
                        operation_id: "move-a".into(),
                        source_profile_id: "destination".into(),
                        source_target_template_id: "destination".into(),
                        destination_profile_id: "fake".into(),
                        destination_target_template_id: "localhost".into(),
                        phase: "failed".into(),
                        queue: "discard".into(),
                        clear_resource_allocation: false,
                        source_additional_mounts: Vec::new(),
                        source_resource_allocation: None,
                        destination_additional_mounts: Vec::new(),
                        destination_resource_allocation: None,
                        checkpoint_retained: true,
                        environment_retained: true,
                        destination_ready: false,
                        queue_admission_started: false,
                        queue_admission_finished: false,
                    }));
                }
            });
        let response = mj_core::runtime::spawn(
            app.oneshot(
                bearer(Request::post("/api/v1/sessions/session-1/resume"))
                    .body(Body::empty())
                    .unwrap(),
            ),
        );
        let request = actions.recv().await.unwrap();
        assert!(matches!(request.action, ControllerAction::Resume { .. }));
        snapshot_tx.send_modify(|snapshot| {
            snapshot.sessions[0].lifecycle = ViewerLifecycleCategory::Live;
        });
        request
            .reply
            .send(ActionOutcome::Accepted {
                session_id: None,
                notice: None,
            })
            .unwrap();
        assert_eq!(
            response.await.unwrap().unwrap().status(),
            StatusCode::ACCEPTED
        );
    }
}

/// `close` is gone (2e3077d9). A resume refused because the session is
/// suspending says what to wait for, in the words the CLI uses now.
// Hard-won: f8f641a2: suspend-then-resume refusal still advised users to use removed close.
#[test]
fn a_resume_refusal_names_what_to_wait_for_in_current_words() {
    let (config, state) = sample_config_state();
    let snapshot = ViewerSnapshot::from_config_state(&config, &state, 1);
    let mut session = snapshot.sessions[0].clone();
    session.lifecycle = ViewerLifecycleCategory::Suspending;
    let refusal = resume_refusal(&session);
    assert!(refusal.contains("wait until it is suspended"), "{refusal}");
    assert!(!refusal.contains("close"), "{refusal}");
}

/// W-2: a failed Move that holds the session's environment withdraws
/// Resume, and the refusal says why and what to do instead, rather than
/// claiming an operation is running.
// Hard-won: ae5e37e5: a failed Move with a retained environment was mistaken for a running operation.
#[test]
fn a_resume_refused_for_a_move_held_environment_names_the_move() {
    let (config, state) = sample_config_state();
    let snapshot = ViewerSnapshot::from_config_state(&config, &state, 1);
    let mut session = snapshot.sessions[0].clone();
    session.lifecycle = ViewerLifecycleCategory::Failed;
    session.move_recovery = Some(Box::new(crate::server::ViewerMoveRecovery {
        failure_notice: None,
        oracle: None,
        oracle_choice: None,
        operation_id: "move-a".into(),
        source_profile_id: "destination".into(),
        source_target_template_id: "destination".into(),
        destination_profile_id: "fake".into(),
        destination_target_template_id: "localhost".into(),
        phase: "failed".into(),
        queue: "discard".into(),
        clear_resource_allocation: false,
        source_additional_mounts: Vec::new(),
        source_resource_allocation: None,
        destination_additional_mounts: Vec::new(),
        destination_resource_allocation: None,
        checkpoint_retained: true,
        environment_retained: true,
        destination_ready: false,
        queue_admission_started: false,
        queue_admission_finished: false,
    }));
    let refusal = resume_refusal(&session);
    assert!(
        refusal.contains("retry the Move to fake / localhost"),
        "{refusal}"
    );
    assert!(!refusal.contains("operation running"), "{refusal}");
    session.move_recovery.as_mut().unwrap().checkpoint_retained = false;
    let refusal = resume_refusal(&session);
    assert!(refusal.contains("destroy the session"), "{refusal}");
    assert!(!refusal.contains("retry the Move"), "{refusal}");
}

/// Launch finding R6-1: `mj resume` on a session with no checkpoint was
/// accepted, and the daemon's resume then failed with "session has no
/// checkpoint" where the caller never saw it. The API now refuses it at once,
/// with that reason, the way it refuses every other resume that cannot work.
// Hard-won: 78245c3a: resume without a checkpoint was accepted and then failed silently.
#[tokio::test]
async fn resuming_a_failed_session_without_a_checkpoint_is_refused_at_once() {
    for prior_use in ["native session", "archived", "sub-agent"] {
        let (app, mut actions, _snapshot_tx, _bundles) =
            api_app(backend_holding_the_session_workspace(), |snapshot| {
                let (config, mut state) = sample_config_state();
                let record = state.sessions.get_mut("session-1").unwrap();
                record.state = mj_core::state::SessionState::Error;
                record.last_error = Some("worker bootstrap failed: operation cancelled".into());
                if prior_use != "native session" {
                    record.native_session_id = None;
                }
                record.archived = prior_use == "archived";
                if prior_use == "sub-agent" {
                    let mut parent = record.clone();
                    parent.id = "parent".into();
                    state
                        .environment_owners
                        .insert(parent.id.clone(), parent.id.clone());
                    state
                        .environment_owners
                        .insert("session-1".into(), parent.id.clone());
                    state.sessions.insert(parent.id.clone(), parent);
                    state.subagents.insert(
                        "session-1".into(),
                        mj_core::subagent::SubagentMetadata {
                            kind: mj_core::subagent::SubagentKind::default(),
                            child_session_id: "session-1".into(),
                            parent_session_id: "parent".into(),
                            task_name: "child".into(),
                            profile_id: "codex-1".into(),
                            model: None,
                            effort: None,
                            working_directory: "/tmp/project".into(),
                            request_key: "launch-child".into(),
                            created_at: "now".into(),
                            noticed_turn: None,
                            reported_finish: None,
                            handback_tool: false,
                            orchestrator: false,
                        },
                    );
                }
                *snapshot = ViewerSnapshot::from_config_state(&config, &state, 1);
            });
        let response = tokio::time::timeout(
            std::time::Duration::from_secs(5),
            app.oneshot(
                bearer(Request::post("/api/v1/sessions/session-1/resume"))
                    .body(Body::empty())
                    .unwrap(),
            ),
        )
        .await
        .expect("the resume was admitted instead of refused")
        .unwrap();

        assert_eq!(response.status(), StatusCode::CONFLICT, "{prior_use}");
        let body = json_body(response).await;
        let error = body["error"].as_str().unwrap();
        assert!(error.contains("session has no checkpoint"), "{error}");
        assert!(error.contains("mj destroy --session session-1"), "{error}");
        assert!(actions.try_recv().is_err(), "no resume reaches the daemon");
    }
}

/// Launch finding R6-1: the published session says whether its record holds
/// a checkpoint, which is what the resume route and the prompt refusal read.
#[test]
fn a_published_session_says_whether_it_has_a_checkpoint() {
    let (config, mut state) = sample_config_state();
    let record = state.sessions.get_mut("session-1").unwrap();
    record.state = mj_core::state::SessionState::Error;
    assert!(record.checkpoint.is_none());
    let snapshot = ViewerSnapshot::from_config_state(&config, &state, 1);
    assert!(!snapshot.sessions[0].has_checkpoint);

    state
        .sessions
        .get_mut("session-1")
        .unwrap()
        .published_mirror_at_ms = Some(1_700_000_000_000);
    let snapshot = ViewerSnapshot::from_config_state(&config, &state, 1);
    assert!(snapshot.sessions[0].has_checkpoint);
    state
        .sessions
        .get_mut("session-1")
        .unwrap()
        .published_mirror_at_ms = None;

    state.sessions.get_mut("session-1").unwrap().checkpoint =
        Some(Box::new(mj_core::state::CheckpointMetadata {
            archive_path: "/private/archive.hel.zip".into(),
            sha256: "a".repeat(64),
            created_at: "now".into(),
            event_frontier: 3,
        }));
    let snapshot = ViewerSnapshot::from_config_state(&config, &state, 1);
    assert!(snapshot.sessions[0].has_checkpoint);
    let published = serde_json::to_string(&snapshot.sessions[0]).unwrap();
    assert!(
        !published.contains("/private/archive.hel.zip"),
        "{published}"
    );
}

#[tokio::test]
async fn resuming_an_unknown_session_is_not_found() {
    let (app, _actions, _snapshot_tx, _bundles) =
        api_app(backend_holding_the_session_workspace(), make_stopped);
    let response = app
        .oneshot(
            bearer(Request::post("/api/v1/sessions/session-404/resume"))
                .body(Body::empty())
                .unwrap(),
        )
        .await
        .unwrap();
    assert_eq!(response.status(), StatusCode::NOT_FOUND);
}

#[test]
fn a_wait_follows_a_running_resume_and_reports_why_a_failed_one_stopped() {
    // While the resume runs, the durable record still says stopped. Answering
    // `stopped` there would tell a caller its session will never come up.
    let mut observation = WaitObservation {
        lifecycle: Some(ViewerLifecycleCategory::Suspended),
        resuming: true,
        ..Default::default()
    };
    assert!(resolve_wait(&observation, &WaitRequest::default()).is_none());

    // The resume failed and rolled the record back, leaving its reason there.
    observation.resuming = false;
    observation.launch_error = Some("resume failed: checkpoint archive is missing".into());
    let decision = resolve_wait(&observation, &WaitRequest::default()).unwrap();
    assert_eq!(decision.outcome, WaitOutcome::Stopped);
    assert_eq!(
        decision.message.as_deref(),
        Some("resume failed: checkpoint archive is missing")
    );
}

/// The child a spawn creates is not in the viewer snapshot yet: that snapshot
/// is republished on a tick. Answering "unknown session" for a spawn that
/// succeeded told the caller its child does not exist while the child was
/// starting, and invited it to spawn a second one.
// Hard-won: 2bc686dc: HTTP spawn returned 404 for children that were already running.
#[tokio::test]
async fn a_spawn_waits_for_its_child_to_appear_instead_of_reporting_it_unknown() {
    let (app, _actions, snapshot_tx, _bundles) =
        api_app(Arc::new(FakeBackend::default()), |snapshot| {
            snapshot.sessions[0].harness_kind = "codex".to_owned();
            snapshot.sessions[0].subagents = mj_core::subagent::SubagentPolicy::Mjolnir {
                orchestrators: false,
                straightforward: None,
                subtle: None,
            };
        });
    let parent = {
        let snapshot = snapshot_tx.borrow();
        snapshot.sessions[0].id.clone()
    };

    // The child reaches the snapshot a moment after the spawn returns from the
    // controller, which is what happens in a live daemon.
    let publisher = mj_core::runtime::spawn({
        let snapshot_tx = snapshot_tx.clone();
        async move {
            tokio::time::sleep(std::time::Duration::from_millis(150)).await;
            let mut snapshot = snapshot_tx.borrow().clone();
            let mut child = snapshot.sessions[0].clone();
            child.id = SPAWNED_CHILD.to_owned();
            child.title = "spawned child".to_owned();
            snapshot.sessions.push(child);
            snapshot_tx.send_replace(snapshot);
        }
    });

    let response = app
        .oneshot(
            bearer(Request::post(format!(
                "/api/v1/sessions/{parent}/subagents"
            )))
            .header(CONTENT_TYPE, "application/json")
            .body(Body::from(
                r#"{"task_name":"probe","instructions":"say ready"}"#,
            ))
            .unwrap(),
        )
        .await
        .unwrap();
    publisher.await.unwrap();

    assert_eq!(response.status(), StatusCode::CREATED);
    let body = json_body(response).await;
    assert_eq!(body["session"]["id"], SPAWNED_CHILD);
    assert_eq!(body["task_name"], "probe");
    assert!(body.get("request_key").is_none(), "{body}");
}

#[tokio::test]
async fn suspension_rejects_destruction_flags_and_removed_routes() {
    for (route, body, expected) in [
        (
            "suspend",
            r#"{"force":true}"#,
            StatusCode::UNPROCESSABLE_ENTITY,
        ),
        (
            "suspend",
            r#"{"delete_branch":true}"#,
            StatusCode::UNPROCESSABLE_ENTITY,
        ),
        (
            "destroy",
            r#"{"force":true}"#,
            StatusCode::UNPROCESSABLE_ENTITY,
        ),
        ("close", "{}", StatusCode::NOT_FOUND),
        ("cancel-turn", "{}", StatusCode::NOT_FOUND),
    ] {
        let (app, mut actions, _, _) = api_app(Arc::new(FakeBackend::default()), |_| {});
        let response = app
            .oneshot(
                bearer(Request::post(format!("/api/v1/sessions/session-1/{route}")))
                    .header(CONTENT_TYPE, "application/json")
                    .body(Body::from(body))
                    .unwrap(),
            )
            .await
            .unwrap();
        assert_eq!(response.status(), expected, "{route}: {body}");
        assert!(actions.try_recv().is_err());
    }
}

/// A quota check starts a new command. A session wait
/// follows it; a wait on the turn before it answers, and names it as `next`.
#[tokio::test]
async fn only_the_session_wait_follows_the_quota_check() {
    let observation = WaitObservation {
        activity: mj_core::activity::ActivityState::CheckingQuota,
        execution: MaterializedExecutionState::Idle,
        last_turn_outcome: Some(completed(7, "end_turn")),
        ..Default::default()
    };
    assert!(resolve_wait(&observation, &WaitRequest::default()).is_none());
    let request = WaitRequest {
        turn_id: Some(7),
        ..Default::default()
    };
    let decision = resolve_wait(&observation, &request).expect("turn 7 ended");
    assert_eq!(decision.outcome, WaitOutcome::Finished);
    let (config, state) = sample_config_state();
    let snapshot = ViewerSnapshot::from_config_state(&config, &state, 1);
    let backend = summarizing_backend();
    let quota_stop = completed(7, "quota_limit");
    let queued = WaitObservation {
        queued: vec![format!("quota-retry-{}", quota_stop.completed_ordinal)],
        last_turn_outcome: Some(quota_stop),
        ..observation.clone()
    };
    assert_eq!(
        resolve_wait(&queued, &request)
            .expect("primary turn ended")
            .outcome,
        WaitOutcome::QuotaLimit,
    );
    assert!(
        resolve_wait(
            &WaitObservation {
                subagent: true,
                ..queued
            },
            &request,
        )
        .is_none()
    );

    let response = finish_wait(
        &backend,
        "session-1",
        &snapshot.sessions[0],
        observation,
        decision,
        None,
    )
    .await
    .unwrap();
    assert_eq!(
        response.next,
        Some(mj_core::activity::ActivityState::CheckingQuota)
    );
}

#[test]
fn session_wait_uses_the_workers_published_jev_activity() {
    use mj_core::activity::ActivityState;
    let root = tempfile::tempdir().unwrap();
    let relay = mj_worker::relay::DurableRelay::open(root.path(), "session-1", "test").unwrap();
    let mut materialized = mj_core::state::MaterializedSession::empty("session-1");
    materialized.last_turn_outcome = Some(completed(7, "end_turn"));
    let mut live = ManagedSessionView {
        attention: Default::default(),
        connected: true,
        connection_generation: 1,
        error: None,
        snapshot: Some(mj_core::state::ManagedSessionSnapshot {
            window: mj_core::state::ProjectionWindow::of(&materialized),
            materialized,
            operational: relay.operational_state().into(),
            subagent_requests: Default::default(),
            subagent_completions: Default::default(),
            subagent_peer_accepted_requests: Default::default(),
            subagent_queue_error: None,
            latest_credential_sync_signal: None,
            worker_build: None,
        }),
    };
    let (config, state) = sample_config_state();
    let snapshot = ViewerSnapshot::from_config_state(&config, &state, 1);
    let mut session = snapshot.sessions[0].clone();
    session.capabilities.prompt = true;
    session.activity_state = Some(ActivityState::Idle { since_ms: None });
    let explicit = WaitRequest {
        turn_id: Some(7),
        ..Default::default()
    };
    for activity in [
        ActivityState::Expecting { since_ms: 10 },
        ActivityState::Background {
            started_at_ms: Some(10),
        },
        ActivityState::CheckingQuota,
        ActivityState::Goal,
        ActivityState::Unrecognized,
    ] {
        live.snapshot.as_mut().unwrap().operational.activity = Some(activity.clone());
        let observation = build_observation(&snapshot, &session, Some(&live), None, None);
        assert_eq!(observation.activity, activity);
        assert!(resolve_wait(&observation, &WaitRequest::default()).is_none());
        assert!(
            resolve_wait(&observation, &explicit).is_some(),
            "turn 7 ended, whatever the session does next"
        );
        let observation = WaitObservation {
            start_status: Some(StartStatus::Submitted { turn_id: 7 }),
            ..observation
        };
        assert!(
            resolve_wait(&observation, &WaitRequest::default()).is_none(),
            "an implicit initial turn target must still follow session activity"
        );
    }
    // Jev can judge a reply finished even with an abandoned background task.
    // Follow the worker's published activity rather than recounting the
    // processes, and rather than the viewer's older copy of it.
    let operational = &mut live.snapshot.as_mut().unwrap().operational;
    operational
        .background_commands
        .push(mj_core::relay::BackgroundCommand {
            id: "leftover".into(),
            started_at_ms: 1,
            command: "sleep infinity".into(),
            can_stop: false,
        });
    operational.activity = Some(ActivityState::Idle { since_ms: Some(20) });
    session.activity_state = Some(ActivityState::Expecting { since_ms: 10 });
    let observation = build_observation(&snapshot, &session, Some(&live), None, None);
    assert_eq!(
        resolve_wait(&observation, &WaitRequest::default())
            .unwrap()
            .outcome,
        WaitOutcome::Finished
    );
    // The daemon's continuation check is published over the worker's state,
    // as the dashboard shows it; the actor's own view never carries it.
    session.activity_state = Some(ActivityState::CheckingQuota);
    let checking = build_observation(&snapshot, &session, Some(&live), None, None);
    assert_eq!(checking.activity, ActivityState::CheckingQuota);
    assert!(resolve_wait(&checking, &WaitRequest::default()).is_none());
    assert!(resolve_wait(&checking, &explicit).is_some());

    live.connected = false;
    session.activity_state = Some(ActivityState::Idle { since_ms: None });
    let disconnected = build_observation(&snapshot, &session, Some(&live), None, None);
    assert!(matches!(
        disconnected.activity,
        ActivityState::Unknown { .. }
    ));
    assert!(resolve_wait(&disconnected, &WaitRequest::default()).is_none());
    assert!(
        resolve_wait(&disconnected, &explicit).is_some(),
        "recorded turn outcomes survive a disconnect"
    );
    session.activity_state = None;
    let unknown = build_observation(&snapshot, &session, None, None, None);
    assert!(resolve_wait(&unknown, &WaitRequest::default()).is_none());
}

/// A turn the quota stopped ended as `quota_limit`, with the recovery's
/// notice, whether or not a resume is scheduled: the resume is a new command.
/// Jev's quota verdict says the same before the recovery is recorded.
#[test]
fn a_quota_stop_ends_the_turn_as_quota_limit_whether_or_not_a_resume_is_scheduled() {
    let turn = completed(10, "end_turn");
    let mut stopped = idle(Some(turn.clone()));
    stopped.quota_recovery = Some(mj_core::continuation::QuotaRecovery {
        user_command_id: "user-request".into(),
        completed_command_id: turn.command_id.clone(),
        profile_id: "test-profile".into(),
        reset_at_ms: Some(1000),
        retry_at_ms: Some(61000),
        notice: "Resumes after the reset".into(),
        submitted: false,
    });
    let on_the_turn = WaitRequest {
        turn_id: Some(10),
        ..WaitRequest::default()
    };
    for retry_at_ms in [Some(61000), None] {
        stopped.quota_recovery.as_mut().unwrap().retry_at_ms = retry_at_ms;
        for request in [&WaitRequest::default(), &on_the_turn] {
            let decision = resolve_wait(&stopped, request).unwrap();
            assert_eq!(decision.outcome, WaitOutcome::QuotaLimit);
            assert_eq!(decision.message.as_deref(), Some("Resumes after the reset"));
        }
    }

    let mut judged = idle(Some(turn.clone()));
    judged.turn_assessment = Some(assessment_of(
        &turn,
        mj_core::assessment::Status::Deferred,
        Some(mj_core::assessment::Action::RecoverQuota),
    ));
    assert_eq!(
        resolve_wait(&judged, &on_the_turn).unwrap().outcome,
        WaitOutcome::QuotaLimit
    );
}

/// Every secret the sample fixture holds: a profile home and environment, a
/// container image and environment, a local repository source, and a native
/// session id. The options route narrows the public projection to a launch
/// decision, so none of them may appear in its body.
const SAMPLE_SECRETS: [&str; 6] = [
    "/highly/secret/codex",
    "secret-token",
    "secret.registry/image",
    "secret-target",
    "/private/source/hel",
    "native-secret-id",
];

#[tokio::test]
async fn options_list_what_a_caller_may_launch_without_leaking_configuration() {
    let (app, _, _, _) = api_app(Arc::new(FakeBackend::default()), |_| {});

    let response = app
        .oneshot(
            bearer(Request::get("/api/v1/options"))
                .body(Body::empty())
                .unwrap(),
        )
        .await
        .unwrap();
    assert_eq!(response.status(), StatusCode::OK);
    assert_eq!(
        response.headers().get(API_VERSION_HEADER).unwrap(),
        API_VERSION
    );

    let body = response.into_body().collect().await.unwrap().to_bytes();
    let text = String::from_utf8(body.to_vec()).unwrap();
    for secret in SAMPLE_SECRETS {
        assert!(
            !text.contains(secret),
            "the launch options published {secret}"
        );
    }
    let body: serde_json::Value = serde_json::from_str(&text).unwrap();

    assert_eq!(body["revision"].as_u64(), Some(1));
    assert_eq!(body["profiles"][0]["id"], "codex-1");
    assert_eq!(body["profiles"][0]["harness"], "codex");
    assert_eq!(body["bundles"][0]["id"], "hel");
    assert_eq!(body["bundles"][0]["repositories"][0]["github"], "owner/hel");

    let targets = body["targets"].as_array().unwrap();
    let raw = targets.iter().find(|target| target["id"] == "raw").unwrap();
    assert_eq!(raw["kind"], "local-bare");
    assert_eq!(raw["requires_project_directory"].as_bool(), Some(true));
    // No host reading covers this target in this test. An unchecked target is
    // unknown, not unavailable: nothing has said it is broken.
    assert_eq!(raw["availability"], "unknown");
    assert!(raw["host"].is_null());
    assert!(raw["unavailable_reason"].is_null());

    // Nothing has been saved as this instance's default.
    assert!(body["default"].is_null());
}

// Hard-won: ba563efa: options said Docker was ready while doctor and the dashboard found no engine.
#[tokio::test]
async fn options_publish_the_daemon_verdicts_without_classifying_host_capacity() {
    use mj_client::availability::AvailabilityVerdict;

    let (app, _, _, _) = api_app(Arc::new(FakeBackend::default()), |snapshot| {
        snapshot.profiles[0].availability = AvailabilityVerdict::Missing {
            reason: "Codex is not installed here.".into(),
        };
        let podman = snapshot
            .targets
            .iter_mut()
            .find(|target| target.id == "podman")
            .unwrap();
        podman.availability = AvailabilityVerdict::Missing {
            reason: "Start Podman and try again.".into(),
        };
        let mut docker = podman.clone();
        docker.id = "docker".into();
        docker.kind = "local-docker".into();
        docker.runtime_missing = true;
        docker.availability = AvailabilityVerdict::Missing {
            reason: "Docker is not installed on this host".into(),
        };
        snapshot.targets.push(docker);
        for (id, kind, availability) in [
            ("apple", "apple-container", AvailabilityVerdict::Available),
            (
                "remote-apple",
                "ssh-apple-container",
                AvailabilityVerdict::Available,
            ),
            (
                "broken-apple",
                "ssh-apple-container",
                AvailabilityVerdict::Missing {
                    reason: "Apple container check exited with status 64.".into(),
                },
            ),
        ] {
            let mut apple = snapshot.targets[0].clone();
            apple.id = id.into();
            apple.kind = kind.into();
            apple.availability = availability;
            snapshot.targets.push(apple);
        }
        snapshot.capacity = vec![crate::server::ViewerTargetCapacity {
            id: "local".into(),
            label: "local".into(),
            target_ids: vec!["docker".into(), "podman".into(), "raw".into()],
            cpu_percent: Some(20),
            memory_used_bytes: None,
            memory_total_bytes: None,
            logical_cores: None,
            container_capacity: None,
            disk_total_bytes: None,
            virtual_machines: None,
            sampled_at_epoch_seconds: Some(1),
            refreshing: false,
            stale: false,
            has_error: false,
            storage: Vec::new(),
        }];
    });
    let response = app
        .clone()
        .oneshot(
            bearer(Request::get("/api/v1/options"))
                .body(Body::empty())
                .unwrap(),
        )
        .await
        .unwrap();
    let body = json_body(response).await;
    let targets = body["targets"].as_array().unwrap();
    let target = |id: &str| targets.iter().find(|target| target["id"] == id).unwrap();

    assert_eq!(target("docker")["availability"], "unavailable");
    assert_eq!(
        target("docker")["unavailable_reason"],
        "Docker is not installed on this host"
    );
    assert_eq!(target("docker")["runtime_missing"], true);
    assert_eq!(target("podman")["availability"], "unavailable");
    assert_eq!(
        target("podman")["unavailable_reason"],
        "Start Podman and try again."
    );
    assert!(target("podman").get("runtime_missing").is_none());
    for id in ["apple", "remote-apple"] {
        assert_eq!(target(id)["availability"], "ready");
        assert!(target(id)["unavailable_reason"].is_null());
    }
    assert_eq!(target("broken-apple")["availability"], "unavailable");
    assert_eq!(
        target("broken-apple")["unavailable_reason"],
        "Apple container check exited with status 64."
    );
    assert_eq!(target("raw")["availability"], "unknown");
    // The previous CLI strictly decodes each profile in the stable options
    // response, even when a daemon has probed its availability.
    #[derive(serde::Deserialize)]
    #[serde(deny_unknown_fields)]
    struct LegacyLaunchProfile {
        id: String,
        harness: String,
    }
    let legacy: LegacyLaunchProfile = serde_json::from_value(body["profiles"][0].clone()).unwrap();
    assert_eq!(legacy.id, "codex-1");
    assert_eq!(legacy.harness, "codex");

    let response = app
        .oneshot(start_request(
            r#"{"profile_id":"codex-1","target_id":"docker","bundle_id":"hel"}"#.into(),
        ))
        .await
        .unwrap();
    assert_eq!(response.status(), StatusCode::BAD_REQUEST);
    assert!(
        json_body(response)
            .await
            .to_string()
            .contains("Docker is not installed on this host")
    );
}

/// A target the daemon has no worker binary for is refused at admission with
/// the reason, before anything is launched (RVE-2); a target it does have one
/// for is admitted.
// Hard-won: a95e5e66: launch admission accepted targets that could not supply a worker.
#[tokio::test]
async fn naming_a_target_with_no_worker_binary_is_refused_with_the_reason() {
    let check: crate::server::WorkerSourceCheck = Arc::new(|target, _bundle| {
        (target == "podman").then(|| {
            "worker source for aarch64 (Darwin) was unavailable when the daemon started: not built"
                .to_owned()
        })
    });
    let (app, mut actions, _snapshot_tx, _bundles) = api_app_with_worker_check(
        Arc::new(FakeBackend::default()),
        |_| {},
        absent_preferences_path(),
        Some(check),
    );
    let response = app
        .oneshot(start_request(
            r#"{"profile_id":"codex-1","target_id":"podman","bundle_id":"hel"}"#.into(),
        ))
        .await
        .unwrap();

    assert_eq!(response.status(), StatusCode::BAD_REQUEST);
    let body = json_body(response).await.to_string();
    assert!(body.contains("podman"), "{body}");
    assert!(body.contains("aarch64 (Darwin)"), "{body}");
    assert!(body.contains("MJ_WORKER_DIR"), "{body}");
    assert!(actions.try_recv().is_err(), "nothing was launched");
}

#[tokio::test]
async fn options_report_the_saved_default_and_publish_only_its_two_identifiers() {
    let directory = tempfile::tempdir().unwrap();
    let path = directory.path().join("go.json");
    mj_core::go::GoPreferences::save_recipe(
        &path,
        PathBuf::from("/private/project"),
        mj_core::go::GoRecipe {
            profile_id: "codex-1".into(),
            target_id: "podman".into(),
            bundle_id: Some("hel".into()),
            project_directory: Some(PathBuf::from("/private/project")),
            create_managed_worktree: None,
            subagents: None,
            additional_mounts: Vec::new(),
            resource_allocation: None,
        },
        true,
    )
    .unwrap();

    let (app, _, _, _) = api_app_with_preferences(Arc::new(FakeBackend::default()), |_| {}, path);
    let response = app
        .oneshot(
            bearer(Request::get("/api/v1/options"))
                .body(Body::empty())
                .unwrap(),
        )
        .await
        .unwrap();
    let body = json_body(response).await;

    assert_eq!(body["default"]["profile_id"], "codex-1");
    assert_eq!(body["default"]["target_id"], "podman");
    // A saved recipe also carries a bundle and a project directory. Those are
    // per-project choices and must not travel as part of the default.
    assert_eq!(body["default"].as_object().unwrap().len(), 2);
    assert!(!body.to_string().contains("/private/project"));
}

// Integration: the API chooses the controller-side fetch remote, then uses
// the canonical project identifier returned by the controller.
#[tokio::test]
async fn isolated_directory_start_uses_the_discovered_project_and_reports_removed_credentials() {
    use mj_core::targets::{CommandExecutor, CommandSpec, ProcessExecutor};

    let repository = tempfile::tempdir().unwrap();
    let git = |args: &[&str]| {
        let mut command = CommandSpec::new("git", args.iter().copied());
        command.cwd = Some(repository.path().to_owned());
        let result = ProcessExecutor.execute(&command).unwrap();
        assert_eq!(result.status, 0, "{result:?}");
    };
    git(&["init", "--quiet"]);
    git(&[
        "remote",
        "add",
        "upstream",
        "https://user:secret@gitlab.example/team/hel.git",
    ]);
    git(&[
        "remote",
        "set-url",
        "--push",
        "upstream",
        "https://gitlab.example/fork/hel.git",
    ]);
    let (app, mut actions, _snapshot, mut bundles) =
        api_app(Arc::new(FakeBackend::default()), |_| {});
    let body = serde_json::json!({
        "profile_id": "codex-1",
        "target_id": "podman",
        "project_directory": repository.path(),
    });
    let mut invalid = body.clone();
    invalid["create_managed_worktree"] = true.into();
    let refused = tokio::select! {
        response = app.clone().oneshot(start_request(invalid.to_string())) => response.unwrap(),
        _ = bundles.recv() => panic!("an invalid directory launch tried to save a project"),
    };
    assert_eq!(refused.status(), StatusCode::BAD_REQUEST);

    let response = mj_core::runtime::spawn(app.oneshot(start_request(body.to_string())));
    let request = bundles.recv().await.unwrap();
    assert!(request.discovered);
    assert_eq!(request.source, "https://gitlab.example/team/hel.git");
    request
        .reply
        .send(Ok(crate::server::CreateBundleResponse {
            bundle_id: "hel".into(),
            project: None,
        }))
        .unwrap();
    let ControllerRequest { action, reply } = actions.recv().await.unwrap();
    let ControllerAction::New {
        bundle_id,
        project_directory,
        ..
    } = action
    else {
        panic!("expected a new session");
    };
    assert_eq!(bundle_id, "hel");
    assert!(project_directory.is_none());
    reply
        .send(ActionOutcome::Accepted {
            session_id: Some("s1".into()),
            notice: None,
        })
        .unwrap();
    let response = response.await.unwrap().unwrap();
    assert_eq!(response.status(), StatusCode::CREATED);
    assert_eq!(
        json_body(response).await["notice"],
        mj_core::remote_git::HTTP_USERINFO_REMOVED
    );
}

/// Save a fast-start default the way `mj go --global-default` does.
fn save_global_default(path: &std::path::Path, profile_id: &str, target_id: &str) {
    mj_core::go::GoPreferences::save_recipe(
        path,
        PathBuf::from("/private/project"),
        mj_core::go::GoRecipe {
            profile_id: profile_id.into(),
            target_id: target_id.into(),
            bundle_id: None,
            project_directory: None,
            create_managed_worktree: None,
            subagents: None,
            additional_mounts: Vec::new(),
            resource_allocation: None,
        },
        true,
    )
    .unwrap();
}

#[tokio::test]
async fn start_without_identifiers_uses_the_saved_default() {
    let directory = tempfile::tempdir().unwrap();
    let path = directory.path().join("go.json");
    save_global_default(&path, "codex-1", "podman");
    let (app, mut actions, _, _) =
        api_app_with_preferences(Arc::new(FakeBackend::default()), |_| {}, path.clone());

    let response =
        mj_core::runtime::spawn(app.oneshot(start_request(r#"{"bundle_id":"hel"}"#.into())));
    let request = actions.recv().await.unwrap();
    let ControllerAction::New {
        profile_id,
        target_id,
        ..
    } = &request.action
    else {
        panic!("expected a New action, got {:?}", request.action);
    };
    // The controller always receives two explicit identifiers, whatever the
    // caller left out: a session whose profile was implicit would be a session
    // nobody could explain afterwards.
    assert_eq!(profile_id, "codex-1");
    assert_eq!(target_id, "podman");
    request
        .reply
        .send(ActionOutcome::Accepted {
            session_id: Some("session-2".into()),
            notice: None,
        })
        .unwrap();
    assert_eq!(
        response.await.unwrap().unwrap().status(),
        StatusCode::CREATED
    );

    // The saved default names the bare target; an explicit request target
    // wins while only the omitted profile falls back to the same file.
    save_global_default(&path, "codex-1", "raw");
    let (app, mut actions, _, _) =
        api_app_with_preferences(Arc::new(FakeBackend::default()), |_| {}, path);
    let body = r#"{"target_id":"podman","bundle_id":"hel"}"#;
    let response = mj_core::runtime::spawn(app.oneshot(start_request(body.into())));
    let request = actions.recv().await.unwrap();
    let ControllerAction::New {
        profile_id,
        target_id,
        ..
    } = &request.action
    else {
        panic!("expected a New action, got {:?}", request.action);
    };
    assert_eq!(profile_id, "codex-1", "the profile falls back");
    assert_eq!(target_id, "podman", "the named target wins");
    request
        .reply
        .send(ActionOutcome::Accepted {
            session_id: Some("session-2".into()),
            notice: None,
        })
        .unwrap();
    assert_eq!(
        response.await.unwrap().unwrap().status(),
        StatusCode::CREATED
    );
}

#[tokio::test]
async fn start_explains_a_saved_default_that_names_a_missing_profile() {
    let directory = tempfile::tempdir().unwrap();
    let path = directory.path().join("go.json");
    save_global_default(&path, "gone", "podman");
    let (app, mut actions, _, _) =
        api_app_with_preferences(Arc::new(FakeBackend::default()), |_| {}, path);

    let response = app
        .oneshot(start_request(r#"{"bundle_id":"hel"}"#.into()))
        .await
        .unwrap();
    assert_eq!(response.status(), StatusCode::BAD_REQUEST);
    let message = json_body(response).await["error"]
        .as_str()
        .unwrap()
        .to_owned();
    // The caller named nothing, so "unknown profile" alone would read as
    // though it had.
    assert!(message.contains("saved default"), "{message}");
    assert!(message.contains("gone"), "{message}");
    assert!(actions.try_recv().is_err());
}

#[tokio::test]
async fn earlier_history_authenticates_validates_the_cursor_and_renders_stored_messages() {
    use mj_core::storage::{TranscriptCursor, TranscriptHistoryPage};
    let cursor = TranscriptCursor {
        position: 10,
        stable_id: "agent:10".into(),
    };
    let backend = Arc::new(FakeBackend {
        history: Some(TranscriptHistoryPage {
            items: vec![Arc::new(mj_core::state::TranscriptItem {
                stable_id: "agent:10".into(),
                position: 10,
                latest_content_event_ordinal: Some(20),
                created_at_ms: 10,
                last_changed_at_ms: 20,
                body: mj_core::state::TranscriptBody::Agent {
                    chunks: vec![
                        serde_json::json!({"content":{"type":"text", "text":"stored answer"}}),
                    ],
                    streaming: false,
                },
            })],
            before: Some(cursor.clone()),
            frontier: 20,
        }),
        ..FakeBackend::default()
    });
    let (app, _actions, _snapshot_tx, _bundles) = api_app(backend.clone(), |snapshot| {
        // A stopped sub-agent has no live conversation, but its stored history
        // is what the viewer's `read_history` capability opens.
        let mut stopped = snapshot.sessions.get("session-1").unwrap().clone();
        stopped.id = "stopped-child".into();
        stopped.subagent_parent_id = Some("session-1".into());
        stopped.lifecycle = crate::server::ViewerLifecycleCategory::Suspended;
        stopped.capabilities.open = false;
        snapshot.sessions.push(stopped);
    });
    let unauthenticated = app
        .clone()
        .oneshot(
            Request::get("/api/v1/sessions/session-1/history")
                .body(Body::empty())
                .unwrap(),
        )
        .await
        .unwrap();
    assert_eq!(unauthenticated.status(), StatusCode::UNAUTHORIZED);
    for url in [
        "/api/v1/sessions/session-1/history?before_position=10",
        "/api/v1/sessions/session-1/history?before_id=agent:10",
    ] {
        let response = app
            .clone()
            .oneshot(bearer(Request::get(url)).body(Body::empty()).unwrap())
            .await
            .unwrap();
        assert_eq!(response.status(), StatusCode::BAD_REQUEST);
    }
    let response = app
        .clone()
        .oneshot(
            bearer(Request::get(
                "/api/v1/sessions/session-1/history?before_position=10&before_id=agent:10",
            ))
            .body(Body::empty())
            .unwrap(),
        )
        .await
        .unwrap();
    assert_eq!(response.status(), StatusCode::OK);
    let body = json_body(response).await;
    assert_eq!(body["items"][0]["text"], "stored answer");
    assert_eq!(body["items"][0]["role"], "agent");
    assert_eq!(body["before"], serde_json::to_value(&cursor).unwrap());
    assert_eq!(body["frontier"], 20);
    assert_eq!(
        *backend.history_cursors.lock().unwrap(),
        vec![Some(cursor.clone())]
    );
    let stopped = app
        .clone()
        .oneshot(
            bearer(Request::get("/api/v1/sessions/stopped-child/history"))
                .body(Body::empty())
                .unwrap(),
        )
        .await
        .unwrap();
    assert_eq!(stopped.status(), StatusCode::OK);
    assert_eq!(
        json_body(stopped).await["items"][0]["text"],
        "stored answer",
        "a stopped child's stored history is served like a live session's"
    );
    let missing = app
        .oneshot(
            bearer(Request::get("/api/v1/sessions/missing/history"))
                .body(Body::empty())
                .unwrap(),
        )
        .await
        .unwrap();
    assert_eq!(missing.status(), StatusCode::NOT_FOUND);
}

fn missing_target_access_error() -> ExportError {
    let record = mj_store::database::test_fixtures::checkpoint_test_session("session-1");
    ExportError::Failed(
        record
            .target_runtime_settings(&mj_core::config::Config::default())
            .unwrap_err()
            .context("resolve export target"),
    )
}

#[tokio::test]
async fn missing_target_access_returns_actionable_conflict_for_branch_and_bundle_exports() {
    for body in [
        r#"{"kind":"bundle"}"#,
        r#"{"kind":"branch","branch":"saved-work"}"#,
    ] {
        let (app, _actions, _snapshots, _bundles) = api_app(
            Arc::new(FakeBackend {
                target_access_missing: true,
                ..Default::default()
            }),
            |_| {},
        );
        let response = app
            .oneshot(
                bearer(Request::post("/api/v1/sessions/session-1/export"))
                    .header(CONTENT_TYPE, "application/json")
                    .body(Body::from(body))
                    .unwrap(),
            )
            .await
            .unwrap();
        assert_eq!(response.status(), StatusCode::CONFLICT);
        let bytes = response.into_body().collect().await.unwrap().to_bytes();
        let body: serde_json::Value = serde_json::from_slice(&bytes).unwrap();
        let error = body["error"].as_str().unwrap();
        assert!(
            error.contains("session-1") && error.contains("podman") && error.contains("Restore"),
            "{error}"
        );
    }
}

fn finished_child_turn(command_id: &str) -> MaterializedTurnOutcome {
    MaterializedTurnOutcome {
        work_facts: None,
        answered_through: None,
        diagnostic: None,
        usage: None,
        command_id: command_id.into(),
        accepted_ordinal: Some(5),
        turn_start_position: Some(5),
        completed_ordinal: 9,
        completed_at_ms: 1,
        outcome: TurnOutcomeKind::Completed {
            stop_reason: "end_turn".into(),
        },
    }
}

/// A child's turn that ended without its report is not an ending, for a wait
/// on that turn or on the newest one: Mjolnir reminds the child, and the wait
/// answers after the reminder turn.
#[test]
fn a_session_wait_follows_a_child_through_its_handback_reminder() {
    let mut observation = WaitObservation {
        execution: MaterializedExecutionState::Idle,
        last_turn_outcome: Some(finished_child_turn("task")),
        ..WaitObservation::default()
    };
    observation.apply_subagent_report(true, &mj_core::subagent::SubagentReport::default(), 0);
    assert_eq!(observation.report_pending_for.as_deref(), Some("task"));
    assert!(resolve_wait(&observation, &WaitRequest::default()).is_none());
    let on_the_turn = WaitRequest {
        turn_id: Some(5),
        ..WaitRequest::default()
    };
    assert!(resolve_wait(&observation, &on_the_turn).is_none());

    // The child handed back its report: the turn ends the wait.
    let mut delivered = WaitObservation {
        execution: MaterializedExecutionState::Idle,
        last_turn_outcome: Some(finished_child_turn("task")),
        ..WaitObservation::default()
    };
    delivered.apply_subagent_report(
        true,
        &mj_core::subagent::SubagentReport {
            handback: Some(mj_core::subagent::SubagentHandback {
                command_id: "task".into(),
                message: "the full report".into(),
                recorded_at_ms: 1,
            }),
            ..Default::default()
        },
        0,
    );
    assert!(delivered.report_pending_for.is_none());
    assert_eq!(
        resolve_wait(&delivered, &on_the_turn).map(|decision| decision.outcome),
        Some(WaitOutcome::Finished)
    );

    // A child without the tool ends its turn as any session does.
    let mut plain = WaitObservation {
        execution: MaterializedExecutionState::Idle,
        last_turn_outcome: Some(finished_child_turn("task")),
        ..WaitObservation::default()
    };
    plain.apply_subagent_report(false, &mj_core::subagent::SubagentReport::default(), 0);
    assert!(resolve_wait(&plain, &WaitRequest::default()).is_some());
}

/// `mj wait` on a child answers with what the child handed back, not the
/// turn's last message, and says so.
#[tokio::test]
async fn a_session_wait_on_a_child_answers_with_its_handback() {
    let (config, state) = sample_config_state();
    let snapshot = ViewerSnapshot::from_config_state(&config, &state, 1);
    let session = &snapshot.sessions[0];
    let backend: Arc<dyn SubagentBackend> = Arc::new(FakeBackend {
        summary: Some(TurnSummary {
            turn_number: 2,
            turn_started_at_ms: 100,
            last_changed_at_ms: 900,
            final_message: Some("Report delivered.".into()),
            tool_calls: 0,
        }),
        ..FakeBackend::default()
    });
    let observation = |report: mj_core::subagent::SubagentReport| {
        let mut observation = WaitObservation {
            execution: MaterializedExecutionState::Idle,
            last_turn_outcome: Some(finished_child_turn("task")),
            ..WaitObservation::default()
        };
        observation.apply_subagent_report(true, &report, 0);
        observation
    };
    let answer = |observation: WaitObservation| {
        let backend = backend.clone();
        async move {
            let decision = resolve_wait(&observation, &WaitRequest::default()).unwrap();
            finish_wait(&backend, "session-1", session, observation, decision, None)
                .await
                .unwrap()
        }
    };

    let response = answer(observation(mj_core::subagent::SubagentReport {
        handback: Some(mj_core::subagent::SubagentHandback {
            command_id: "task".into(),
            message: "the full report".into(),
            recorded_at_ms: 1,
        }),
        ..Default::default()
    }))
    .await;
    assert_eq!(response.final_message.as_deref(), Some("the full report"));
    assert_eq!(response.report_source.as_deref(), Some("handback"));

    // The reminder could not be sent: the last message stands, and says so.
    let response = answer(observation(mj_core::subagent::SubagentReport {
        reminder_failed_for: Some("task".into()),
        ..Default::default()
    }))
    .await;
    assert_eq!(response.final_message.as_deref(), Some("Report delivered."));
    assert_eq!(response.report_source.as_deref(), Some("last_message"));
}

/// A live actor that has not delivered its first projection, so a wait reads
/// the session's turn state from the store on every decision.
fn actor_without_projection() -> ManagedSessionView {
    ManagedSessionView {
        attention: Default::default(),
        snapshot: None,
        connected: true,
        connection_generation: 1,
        error: None,
    }
}

/// Copy the fixture session as a second one, which the tests' revisions
/// change while the first is waited on.
fn add_second_session(snapshot: &mut ViewerSnapshot) {
    let mut other = snapshot.sessions[0].clone();
    other.id = "session-2".into();
    snapshot.sessions.push(other);
}

fn spawn_wait(
    app: axum::Router,
    body: &'static str,
) -> mj_core::runtime::JoinHandle<Result<Response, std::convert::Infallible>> {
    mj_core::runtime::spawn(
        app.oneshot(
            bearer(Request::post("/api/v1/sessions/session-1/wait"))
                .header(CONTENT_TYPE, "application/json")
                .body(Body::from(body))
                .unwrap(),
        ),
    )
}

/// The controller republishes its snapshot for every revision of any session.
/// A waiter on an idle session must not decide again, or read the store, for
/// a revision that leaves its own session unchanged: twenty idle `mj wait`
/// callers beside three streaming sessions kept the daemon above two cores.
/// It must still answer as soon as its own session asks for input.
// Hard-won: f5c83878: waiters opened the database repeatedly on unrelated session changes.
// Hard-won: 8c88175f7: wait wakeups linearly searched the entire session history.
#[tokio::test(start_paused = true)]
async fn a_waiter_reads_nothing_for_other_sessions_revisions_and_answers_its_own() {
    let backend = Arc::new(FakeBackend {
        live_view: Some(actor_without_projection()),
        turn_states: Mutex::new(vec![Some(TurnState {
            last_command_result: None,
            queued_command_ids: Vec::new(),
            execution: MaterializedExecutionState::Running { started_at_ms: 10 },
            active_turn: Some(MaterializedTurn {
                command_id: "prompt-1".into(),
                accepted_ordinal: Some(5),
                turn_start_position: 6,
                started_at_ms: 10,
                steered_into: None,
            }),
            last_turn_outcome: None,
        })]),
        ..FakeBackend::default()
    });
    let (app, _actions, snapshot_tx, _bundles) = api_app(backend.clone(), |snapshot| {
        add_second_session(snapshot);
        for index in 0..6_000 {
            let mut history = snapshot.sessions.get("session-1").unwrap().clone();
            history.id = format!("history-{index:06}");
            snapshot.sessions.push(history);
        }
    });
    let reads = || {
        backend
            .turn_state_reads
            .load(std::sync::atomic::Ordering::SeqCst)
    };
    super::wait::SKIPPED_WAIT_PASSES.with(|skipped| skipped.set(0));
    let waiter = spawn_wait(app, r#"{"return_on_input":true,"timeout_secs":600}"#);
    tokio::time::sleep(Duration::from_millis(10)).await;
    assert_eq!(reads(), 1, "the first pass decides");
    crate::server::take_viewer_session_scan_visits();

    for revision in 0..50 {
        snapshot_tx.send_modify(|snapshot| {
            snapshot.revision += 1;
            let other = snapshot.sessions.0.get_mut("session-2").unwrap();
            other.title = format!("streaming {revision}");
            other.latest_event_ordinal = revision;
        });
        tokio::time::sleep(Duration::from_millis(10)).await;
    }
    assert_eq!(reads(), 1, "other sessions' revisions read nothing");
    assert_eq!(
        backend
            .startup_reads
            .load(std::sync::atomic::Ordering::SeqCst),
        1
    );
    assert_eq!(
        backend
            .report_reads
            .load(std::sync::atomic::Ordering::SeqCst),
        1
    );
    assert_eq!(
        super::wait::SKIPPED_WAIT_PASSES.with(std::cell::Cell::get),
        50,
        "every publication woke the waiter, and none needed a decision"
    );
    assert_eq!(
        crate::server::take_viewer_session_scan_visits(),
        0,
        "unrelated revisions must not walk historical viewer rows"
    );
    assert!(!waiter.is_finished());

    snapshot_tx.send_modify(|snapshot| {
        snapshot.revision += 1;
        snapshot
            .sessions
            .0
            .get_mut("session-1")
            .unwrap()
            .pending_elicitations = vec![input_request()];
    });
    let response = tokio::time::timeout(Duration::from_secs(1), waiter)
        .await
        .expect("the waiter answers its own session's change at once")
        .unwrap()
        .unwrap();
    assert_eq!(response.status(), StatusCode::OK);
    assert_eq!(json_body(response).await["outcome"], "input_required");
    assert_eq!(reads(), 2);
}

// Hard-won: 396e2d49: a committed turn change was filtered before its viewer row changed.
#[tokio::test(start_paused = true)]
async fn a_waiter_answers_a_durable_turn_change_before_the_viewer_row_changes() {
    let backend = Arc::new(FakeBackend {
        live_view: Some(actor_without_projection()),
        turn_states: Mutex::new(vec![Some(TurnState {
            last_command_result: None,
            queued_command_ids: Vec::new(),
            execution: MaterializedExecutionState::Running { started_at_ms: 10 },
            active_turn: Some(MaterializedTurn {
                command_id: "task".into(),
                accepted_ordinal: Some(5),
                turn_start_position: 6,
                started_at_ms: 10,
                steered_into: None,
            }),
            last_turn_outcome: None,
        })]),
        summary: Some(TurnSummary {
            turn_number: 1,
            turn_started_at_ms: 10,
            last_changed_at_ms: 900,
            final_message: Some("Completed.".into()),
            tool_calls: 0,
        }),
        ..FakeBackend::default()
    });
    let (app, _actions, snapshot_tx, _bundles) = api_app(backend.clone(), |_| {});
    let waiter = spawn_wait(app, r#"{"turn_id":5,"timeout_secs":600}"#);
    tokio::time::sleep(Duration::from_millis(10)).await;
    assert!(!waiter.is_finished());
    *backend.turn_states.lock().unwrap() = vec![Some(TurnState {
        last_command_result: None,
        queued_command_ids: Vec::new(),
        execution: MaterializedExecutionState::Idle,
        active_turn: None,
        last_turn_outcome: Some(finished_child_turn("task")),
    })];
    backend
        .wait_revision
        .fetch_add(1, std::sync::atomic::Ordering::SeqCst);
    snapshot_tx.send_modify(|snapshot| snapshot.revision += 1);
    let response = tokio::time::timeout(Duration::from_secs(1), waiter)
        .await
        .expect("the committed turn ends the wait without a changed viewer row")
        .unwrap()
        .unwrap();
    assert_eq!(json_body(response).await["outcome"], "finished");
    assert_eq!(
        backend
            .turn_state_reads
            .load(std::sync::atomic::Ordering::SeqCst),
        2
    );
}

/// A child's report lands in the durable records, which republish the
/// snapshot without changing the child's row. The waiter must decide again
/// then, and answer with the report.
#[tokio::test(start_paused = true)]
async fn a_waiter_answers_when_its_child_s_report_lands() {
    let backend = Arc::new(FakeBackend {
        live_view: Some(actor_without_projection()),
        turn_states: Mutex::new(vec![Some(TurnState {
            last_command_result: None,
            queued_command_ids: Vec::new(),
            execution: MaterializedExecutionState::Idle,
            active_turn: None,
            last_turn_outcome: Some(finished_child_turn("task")),
        })]),
        summary: Some(TurnSummary {
            turn_number: 1,
            turn_started_at_ms: 100,
            last_changed_at_ms: 900,
            final_message: Some("Report delivered.".into()),
            tool_calls: 0,
        }),
        child_report: Mutex::new(Some((true, mj_core::subagent::SubagentReport::default()))),
        ..FakeBackend::default()
    });
    let (app, _actions, snapshot_tx, _bundles) = api_app(backend.clone(), |snapshot| {
        add_second_session(snapshot);
        snapshot.sessions[0].activity_state =
            Some(mj_core::activity::ActivityState::Idle { since_ms: None });
    });
    let waiter = spawn_wait(app, r#"{"turn_id":5,"timeout_secs":600}"#);
    tokio::time::sleep(Duration::from_millis(10)).await;
    assert!(!waiter.is_finished(), "the child still owes its report");

    *backend.child_report.lock().unwrap() = Some((
        true,
        mj_core::subagent::SubagentReport {
            handback: Some(mj_core::subagent::SubagentHandback {
                command_id: "task".into(),
                message: "the full report".into(),
                recorded_at_ms: 1,
            }),
            ..Default::default()
        },
    ));
    backend
        .wait_revision
        .fetch_add(1, std::sync::atomic::Ordering::SeqCst);
    snapshot_tx.send_modify(|snapshot| snapshot.revision += 1);
    let response = tokio::time::timeout(Duration::from_secs(1), waiter)
        .await
        .expect("the landed report ends the wait")
        .unwrap()
        .unwrap();
    let body = json_body(response).await;
    assert_eq!(body["outcome"], "finished");
    assert_eq!(body["final_message"], "the full report");
    assert_eq!(body["report_source"], "handback");
}

/// A review that cannot start answers 409 with the reason written for the
/// person, not a 500 behind a log reference.
// Hard-won: 6b96d591: a review that could not start was returned as a 500 behind a log reference.
#[tokio::test]
async fn a_review_that_cannot_start_is_a_conflict_with_its_reason() {
    let (app, mut actions, _snapshot_tx, _bundles) =
        api_app(Arc::new(FakeBackend::default()), |_| {});
    let listener = tokio::net::TcpListener::bind("127.0.0.1:0").await.unwrap();
    let client = mj_client::http::HttpDaemonClient::new(
        format!("http://{}", listener.local_addr().unwrap()),
        "test-api-token",
    )
    .unwrap();
    let server = mj_core::runtime::AbortOnDropHandle::new(mj_core::runtime::spawn(async move {
        axum::serve(listener, app).await.unwrap()
    }));
    let response =
        mj_core::runtime::spawn(async move { client.start_turn_review("session-1").await });
    let request = tokio::time::timeout(Duration::from_secs(5), actions.recv())
        .await
        .unwrap()
        .unwrap();
    request
        .reply
        .send(ActionOutcome::Refused(
            mj_core::refusal::Refusal::precondition(
                "prompts are queued; the review waits for them",
            ),
        ))
        .unwrap();
    let error = response.await.unwrap().unwrap_err();
    let error = error
        .downcast_ref::<mj_client::http::HttpApiError>()
        .unwrap();
    assert_eq!(error.status(), StatusCode::CONFLICT);
    assert_eq!(
        error.message,
        "prompts are queued; the review waits for them"
    );
    drop(server);
}

#[tokio::test]
async fn review_status_reports_the_open_review_or_none() {
    let (app, _actions, snapshot_tx, _bundles) = api_app(Arc::new(FakeBackend::default()), |_| {});
    let get = || {
        bearer(Request::get("/api/v1/sessions/session-1/review"))
            .body(Body::empty())
            .unwrap()
    };
    let response = app.clone().oneshot(get()).await.unwrap();
    assert_eq!(response.status(), StatusCode::OK);
    let body = json_body(response).await;
    assert_eq!(body["session_id"], "session-1");
    assert!(body["review"].is_null(), "{body}");
    assert_eq!(body["trigger"], "off");

    snapshot_tx.send_modify(|snapshot| {
        let mut session = snapshot
            .sessions
            .iter()
            .find(|session| session.id == "session-1")
            .unwrap()
            .clone();
        session.review_trigger = mj_core::config::ReviewTrigger::Push;
        session.turn_review = Some(Box::new(crate::server::ViewerTurnReview {
            child_session_id: None,
            status: "sending findings to the primary agent…".into(),
            roles: vec![crate::server::ViewerReviewRole {
                label: "reviewer".into(),
                state: "findings".into(),
                child_session_id: Some("reviewer-child".into()),
            }],
            verdict: Some(crate::server::ViewerReviewVerdict {
                kind: "findings".into(),
                text: "[P1] src/lib.rs:1 -- unbounded retry loop".into(),
            }),
        }));
        snapshot.sessions.push(session);
    });
    let body = json_body(app.clone().oneshot(get()).await.unwrap()).await;
    assert_eq!(body["trigger"], "push");
    assert!(body["review"].get("tier").is_none());
    assert_eq!(body["review"]["roles"][0]["state"], "findings");
    assert_eq!(body["review"]["verdict"]["kind"], "findings");

    let response = app
        .oneshot(
            bearer(Request::get("/api/v1/sessions/no-such-session/review"))
                .body(Body::empty())
                .unwrap(),
        )
        .await
        .unwrap();
    assert_eq!(response.status(), StatusCode::NOT_FOUND);
}

#[tokio::test]
async fn recovery_prompt_identity_is_forwarded_to_the_worker() {
    let backend = Arc::new(FakeBackend {
        live_view: Some(live_view("flash", &["high"])),
        ..FakeBackend::default()
    });
    let (app, _, _, _) = api_app(backend.clone(), |snapshot| {
        snapshot.sessions[0].capabilities.prompt = true;
    });
    for (text, command_id) in [
        ("/clear", "clear-1"),
        ("/clear", "clear-1"),
        ("restart attempt", "restart-1"),
    ] {
        let response = app
            .clone()
            .oneshot(
                bearer(Request::post("/api/v1/sessions/session-1/prompt"))
                    .header(CONTENT_TYPE, "application/json")
                    .body(Body::from(
                        serde_json::json!({
                            "text": text, "command_id": command_id
                        })
                        .to_string(),
                    ))
                    .unwrap(),
            )
            .await
            .unwrap();
        assert_eq!(response.status(), StatusCode::ACCEPTED);
        assert_eq!(json_body(response).await["turn_id"], 1);
    }
    let submissions = backend.submissions.lock().unwrap();
    assert_eq!(
        submissions
            .iter()
            .map(|(id, _)| id.as_str())
            .collect::<Vec<_>>(),
        vec!["clear-1", "clear-1", "restart-1"]
    );
    for ((_, command), text) in submissions
        .iter()
        .zip(["/clear", "/clear", "restart attempt"])
    {
        assert!(
            matches!(command, mj_core::relay::RelayCommand::Prompt { prompt: actual, .. } if matches!(actual.as_slice(), [agent_client_protocol::v1::schema::ContentBlock::Text(block)] if block.text == text))
        );
    }
}

#[tokio::test]
async fn recovery_queue_cancellation_uses_the_authenticated_live_worker() {
    let backend = Arc::new(FakeBackend {
        live_view: Some(live_view("flash", &["high"])),
        ..FakeBackend::default()
    });
    let (app, _, _, _) = api_app(backend.clone(), |_| {});
    let response = app
        .oneshot(
            bearer(Request::post(
                "/api/v1/sessions/session-1/queued-prompts/clear",
            ))
            .header(CONTENT_TYPE, "application/json")
            .body(Body::from(r#"{"command_id":"clear-old-queue"}"#))
            .unwrap(),
        )
        .await
        .unwrap();
    assert_eq!(response.status(), StatusCode::ACCEPTED);
    assert_eq!(json_body(response).await["turn_id"], 1);
    let submissions = backend.submissions.lock().unwrap();
    assert_eq!(submissions[0].0, "clear-old-queue");
    assert!(matches!(
        submissions[0].1,
        mj_core::relay::RelayCommand::ClearQueuedPrompts
    ));
}

#[test]
fn old_prompt_requests_remain_wire_compatible_and_recovery_ids_roundtrip() {
    let old: PromptRequest = serde_json::from_str(r#"{"text":"hello"}"#).unwrap();
    assert_eq!(old.command_id, None);
    assert_eq!(
        serde_json::to_value(old).unwrap(),
        serde_json::json!({"text":"hello"})
    );
    let new: PromptRequest =
        serde_json::from_str(r#"{"text":"/clear","command_id":"restart-1"}"#).unwrap();
    assert_eq!(new.command_id.as_deref(), Some("restart-1"));
}

// Hard-won: 8ba3d377e: the Web control lost the type and identity of a queued setting.
#[tokio::test]
async fn published_apply_queued_crosses_the_api_without_retargeting_or_child_actions() {
    let (app, mut actions, _snapshot_tx, _bundles) =
        api_app(Arc::new(FakeBackend::default()), |snapshot| {
            with_a_running_subagent(snapshot);
            // A stale dashboard says idle; the worker must decide the exact command.
            assert!(
                !snapshot
                    .sessions
                    .0
                    .get("session-1")
                    .unwrap()
                    .capabilities
                    .interrupt_turn
            );
        });
    let command = mj_core::relay::RelayCommand::ApplyQueuedFor {
        active_prompt_id: "parent-turn".into(),
        queued_command_id: "change-model".into(),
    };
    let response = mj_core::runtime::spawn(
        app.oneshot(
            bearer(Request::post("/api/v1/sessions/session-1/turn-control"))
                .header(CONTENT_TYPE, "application/json")
                .body(Body::from(serde_json::to_vec(&command).unwrap()))
                .unwrap(),
        ),
    );
    let request = match tokio::time::timeout(Duration::from_secs(5), actions.recv())
        .await
        .expect("published control reaches the controller")
    {
        Some(request) => request,
        None => {
            let response = response.await.unwrap().unwrap();
            let status = response.status();
            let body = response.into_body().collect().await.unwrap().to_bytes();
            panic!(
                "control returned {status}: {}",
                String::from_utf8_lossy(&body)
            );
        }
    };
    assert_eq!(
        request.action,
        ControllerAction::TurnControl {
            session_id: "session-1".into(),
            command,
        }
    );
    request
        .reply
        .send(super::super::ActionOutcome::accepted())
        .unwrap();
    assert_eq!(
        response.await.unwrap().unwrap().status(),
        StatusCode::ACCEPTED
    );
    assert!(actions.try_recv().is_err());
}

#[tokio::test]
async fn the_subagent_list_api_excludes_reviewer_children() {
    const MARKER: &str = "MJ_TEST_REVIEWER_LIST_API";
    if std::env::var_os(MARKER).is_none() {
        let root = tempfile::tempdir().unwrap();
        mj_targets::test_isolation::IsolatedTest::new(mj_targets::test_isolation::test_name(
            module_path!(),
            "the_subagent_list_api_excludes_reviewer_children",
        ))
        .env(MARKER, "1")
        .isolated_store(root.path())
        .run();
        return;
    }
    let _writer = mj_store::database::install_isolated_test_writer();
    let parent = mj_store::database::test_fixtures::checkpoint_test_session("session-1");
    let child = mj_store::database::test_fixtures::checkpoint_test_session("review-child");
    mj_store::database::save_session(&parent).unwrap();
    let relation = mj_core::subagent::SubagentRecord {
        task_type: None,
        spawn_worktree: None,
        resume_with_parent: false,
        kind: mj_core::subagent::SubagentKind::Reviewer,
        reviewer_launch: None,
        child_session_id: child.id.clone(),
        parent_session_id: parent.id.clone(),
        task_name: "review".into(),
        profile_id: "codex".into(),
        model: None,
        effort: None,
        working_directory: Default::default(),
        initial_prompt: "review".into(),
        request_key: "review-child-request".into(),
        created_at: parent.created_at.clone(),
        noticed_turn: None,
        reported_finish: None,
        handback_tool: true,
        orchestrator: false,
    };
    mj_store::database::save_subagent_session(&child, &relation).unwrap();
    let (app, _, _, _) = api_app(Arc::new(FakeBackend::default()), |_| {});
    let response = app
        .oneshot(
            bearer(Request::get("/api/v1/sessions/session-1/subagents"))
                .body(Body::empty())
                .unwrap(),
        )
        .await
        .unwrap();
    assert_eq!(response.status(), StatusCode::OK);
    assert_eq!(
        json_body(response).await["subagents"],
        serde_json::json!([])
    );
}

#[tokio::test]
async fn finished_review_api_returns_reviewer_output_after_the_child_is_gone() {
    const MARKER: &str = "MJ_TEST_FINISHED_REVIEW_API";
    if std::env::var_os(MARKER).is_none() {
        let root = tempfile::tempdir().unwrap();
        mj_targets::test_isolation::IsolatedTest::new(mj_targets::test_isolation::test_name(
            module_path!(),
            "finished_review_api_returns_reviewer_output_after_the_child_is_gone",
        ))
        .env(MARKER, "1")
        .isolated_store(root.path())
        .run();
        return;
    }
    let _writer = mj_store::database::install_isolated_test_writer();
    let parent = mj_store::database::test_fixtures::checkpoint_test_session("session-1");
    let child = mj_store::database::test_fixtures::checkpoint_test_session("review-child-1");
    mj_store::database::save_session(&parent).unwrap();
    mj_store::database::save_session(&child).unwrap();
    let database = mj_store::database::database_path();
    mj_store::database::record_subagent_handback(
        &child.id,
        &mj_core::subagent::SubagentHandback {
            command_id: "review-prompt".into(),
            message: "The parser drops queued input.".into(),
            recorded_at_ms: 100,
        },
    )
    .unwrap();
    let (mut driver, _) = mj_review::driver::TurnReviewDriver::start(
        mj_core::review::driver::TurnReviewSeed {
            task: "inspect the parser".into(),
            user_messages: Vec::new(),
            declined: Vec::new(),
            brief: None,
        },
        "api-review".into(),
        std::num::NonZeroUsize::new(1).unwrap(),
    );
    driver.delta_captured(vec![mj_core::relay::RepoDelta {
        stacked: None,
        root: "/workspace/app".into(),
        base_commit: Some("basecommit".into()),
        head_commit: Some("headcommit".into()),
        baseline_tree: Some("before".into()),
        current_tree: "after".into(),
        patch: "+one".into(),
        ..Default::default()
    }]);
    let command = driver.snapshot().roles[0].command_id.clone();
    driver.role_turn_completed(&command, &child.id, "The parser drops queued input.");
    let state = mj_core::storage::TurnReviewState {
        open_reviews: vec![mj_core::storage::OpenReview {
            active: Some("api-review".into()),
            active_group: Some(mj_core::storage::ActiveReviewGroup {
                driver: driver.snapshot(),
                reviewers: vec![mj_core::review::settings::ResolvedReviewSettings {
                    profile: "codex".into(),
                    main: mj_core::review::settings::ReviewModelSettings {
                        model: Some("gpt-6-terra".into()),
                        effort: Some("xhigh".into()),
                        fast_mode: false,
                    },
                    autoconfigured: false,
                    reservation: Default::default(),
                }],
                registrations: vec![mj_core::storage::ReviewerRegistration {
                    role: "reviewer-1".into(),
                    request_key: "review-key".into(),
                    child_session_id: Some(child.id.clone()),
                }],
                brief_writer: None,
            }),
        }],
        ..Default::default()
    };
    mj_store::database::save_reviewer_outcome(
        &parent.id,
        &state,
        vec![mj_store::database::AcceptedReport {
            review_id: "api-review".into(),
            role: "reviewer-1".into(),
            text: "The parser drops queued input.".into(),
        }],
    )
    .unwrap();
    mj_store::database::close_turn_review_state(
        &parent.id,
        "api-review",
        &mj_core::storage::TurnReviewState {
            open_reviews: Vec::new(),
            ..state
        },
        mj_core::storage::FinishedReviewResolution::Completed,
    )
    .unwrap();
    mj_store::database::delete_session(&child.id).unwrap();
    let connection = rusqlite::Connection::open(&database).unwrap();
    connection
        .execute("DELETE FROM subagent_sessions", [])
        .unwrap();
    connection
        .execute("DELETE FROM subagent_handbacks", [])
        .unwrap();
    drop(connection);

    let (app, _, _, _) = api_app(Arc::new(FakeBackend::default()), |_| {});
    let response = app
        .clone()
        .oneshot(
            bearer(Request::get("/api/v1/sessions/session-1/reviews"))
                .body(Body::empty())
                .unwrap(),
        )
        .await
        .unwrap();
    assert_eq!(response.status(), StatusCode::OK);
    let body = json_body(response).await;
    assert_eq!(body["session_id"], "session-1");
    assert_eq!(body["review"]["review_id"], "api-review");
    assert_eq!(body["review"]["resolution"], "completed");
    assert_eq!(body["review"]["roles"][0]["role"], "reviewer-1");
    assert_eq!(body["review"]["roles"][0]["profile"], "codex");
    assert_eq!(body["review"]["roles"][0]["model"], "gpt-6-terra");
    assert_eq!(body["review"]["roles"][0]["effort"], "xhigh");
    assert_eq!(
        body["review"]["roles"][0]["handback"],
        "The parser drops queued input."
    );
    assert_eq!(body["review"]["roles"][0]["verdict"]["verdict"], "findings");

    let response = app
        .oneshot(
            bearer(Request::get(
                "/api/v1/sessions/session-1/reviews?review=missing",
            ))
            .body(Body::empty())
            .unwrap(),
        )
        .await
        .unwrap();
    assert_eq!(response.status(), StatusCode::NOT_FOUND);
}

#[tokio::test]
async fn session_review_api_rejects_the_legacy_on_mode() {
    let (app, actions, _, _) = api_app(Arc::new(FakeBackend::default()), |_| {});
    let response = app
        .oneshot(start_request(
            r#"{"profile_id":"codex-1","target_id":"raw","review":{"mode":"on"}}"#.into(),
        ))
        .await
        .unwrap();
    assert_eq!(response.status(), StatusCode::UNPROCESSABLE_ENTITY);
    let body = response.into_body().collect().await.unwrap().to_bytes();
    let message = String::from_utf8_lossy(&body);
    for value in ["inherit", "off", "push"] {
        assert!(message.contains(value), "{message}");
    }
    assert!(actions.is_empty());
}

/// Per-turn review was removed. A public request for it is refused with the
/// way to proceed, while a stored action that still says `turn` reads as push.
#[tokio::test]
async fn session_review_api_refuses_turn_and_says_what_to_use() {
    let (app, actions, _, _) = api_app(Arc::new(FakeBackend::default()), |_| {});
    let response = app
        .oneshot(start_request(start_body(
            r#", "review":{"mode":"turn","reviewers":[]}"#,
        )))
        .await
        .unwrap();
    assert_eq!(response.status(), StatusCode::UNPROCESSABLE_ENTITY);
    let body = response.into_body().collect().await.unwrap().to_bytes();
    let message = String::from_utf8_lossy(&body);
    assert!(message.contains("Per-turn review was removed"), "{message}");
    assert!(message.contains("push"), "{message}");
    assert!(actions.is_empty());

    let stored: ControllerAction = serde_json::from_str(
        r#"{"action":"new","profile_id":"codex-1","bundle_id":"project","target_id":"raw","review":{"mode":"turn"}}"#,
    )
    .unwrap();
    let ControllerAction::New { review, .. } = stored else {
        panic!("expected new-session action");
    };
    assert_eq!(
        review,
        Some(mj_core::config::SessionReview::Push { reviewers: None })
    );
}

#[tokio::test]
async fn session_review_api_rejects_stored_legacy_fields() {
    let (app, actions, _, _) = api_app(Arc::new(FakeBackend::default()), |_| {});
    let response = app
        .oneshot(start_request(start_body(
            r#", "review":{"mode":"push","model":"gpt-6-astra","count":2}"#,
        )))
        .await
        .unwrap();
    assert_eq!(response.status(), StatusCode::UNPROCESSABLE_ENTITY);
    assert!(actions.is_empty());
}

#[tokio::test]
async fn session_review_api_forwards_an_explicitly_empty_reviewer_list() {
    let (app, mut actions, _, _) = api_app(Arc::new(FakeBackend::default()), |_| {});
    let response = mj_core::runtime::spawn(app.oneshot(start_request(start_body(
        r#", "review":{"mode":"push","reviewers":[]}"#,
    ))));
    let request = actions.recv().await.unwrap();
    let ControllerAction::New { review, .. } = request.action else {
        panic!("expected new-session action");
    };
    assert_eq!(
        review,
        Some(mj_core::config::SessionReview::Push {
            reviewers: Some(Vec::new()),
        })
    );
    request
        .reply
        .send(ActionOutcome::Refused(
            mj_core::refusal::Refusal::precondition("test complete"),
        ))
        .unwrap();
    assert_eq!(
        response.await.unwrap().unwrap().status(),
        StatusCode::CONFLICT
    );
}

// Hard-won: 06cfc1cfe: reviewer-only flags replaced before-push review with end-of-turn.
#[tokio::test]
async fn session_review_api_accepts_inherit_and_forwards_its_settings() {
    let (app, mut actions, _, _) = api_app(Arc::new(FakeBackend::default()), |_| {});
    let response = mj_core::runtime::spawn(app.oneshot(start_request(start_body(
        r#", "review":{"mode":"inherit","reviewers":[{"model":"gpt-6-astra","effort":"high"}]}"#,
    ))));
    let request = actions.recv().await.unwrap();
    let ControllerAction::New { review, .. } = request.action else {
        panic!("expected new-session action");
    };
    assert_eq!(
        review,
        Some(mj_core::config::SessionReview::Inherit {
            reviewers: Some(vec![mj_core::config::SubagentChoice {
                model: "gpt-6-astra".into(),
                effort: Some("high".into())
            }]),
        })
    );
    request
        .reply
        .send(ActionOutcome::Refused(
            mj_core::refusal::Refusal::precondition("test complete"),
        ))
        .unwrap();
    assert_eq!(
        response.await.unwrap().unwrap().status(),
        StatusCode::CONFLICT
    );
}

// Hard-won: #1450: a harness completion without an accepted ordinal reopened the first prompt wait.
#[test]
fn harness_completion_answers_started_prompts_but_not_queued_prompts() {
    let mut outcome = completed(20, "end_turn");
    outcome.command_id = mj_core::continuation::harness_turn_id(15);
    outcome.accepted_ordinal = None;
    outcome.turn_start_position = Some(15);
    outcome.answered_through = Some(15);
    let mut observation = idle(Some(outcome));
    observation.activity = mj_core::activity::ActivityState::Idle { since_ms: None };
    observation.start_status = Some(StartStatus::Submitted { turn_id: 7 });
    assert!(resolve_wait(&observation, &WaitRequest::default()).is_some());
    let request = WaitRequest {
        turn_id: Some(7),
        ..Default::default()
    };
    assert!(resolve_wait(&observation, &request).is_some());
    observation
        .last_turn_outcome
        .as_mut()
        .unwrap()
        .answered_through = Some(6);
    // Stored answers do not change when the queue changes.
    let (config, state) = sample_config_state();
    let snapshot = ViewerSnapshot::from_config_state(&config, &state, 1);
    let durable = TurnState {
        last_command_result: None,
        queued_command_ids: Vec::new(),
        execution: MaterializedExecutionState::Idle,
        active_turn: None,
        last_turn_outcome: observation.last_turn_outcome.clone(),
    };
    let durable_observation =
        build_observation(&snapshot, &snapshot.sessions[0], None, Some(&durable), None);
    assert!(resolve_wait(&durable_observation, &request).is_none());
    observation.queued.push("queued-prompt".into());
    assert!(resolve_wait(&observation, &request).is_none());
    // Hard-won: #1450 review: a queued prompt that started read as answered by the older harness turn.
    observation.queued.clear();
    observation.active_turn = Some(MaterializedTurn {
        command_id: "queued-prompt".into(),
        accepted_ordinal: Some(7),
        turn_start_position: 21,
        started_at_ms: 0,
        steered_into: None,
    });
    assert!(resolve_wait(&observation, &request).is_none());
}

// Hard-won: #1450 review: a wait for a running prompt ended on a queued prompt's rejection
#[test]
fn queued_rejection_does_not_finish_the_running_prompt_wait() {
    let mut outcome = completed(7, "error");
    outcome.answered_through = Some(4);
    outcome.outcome = TurnOutcomeKind::Rejected {
        reason: None,
        message: "transport failed".into(),
    };
    let observation = idle(Some(outcome));
    assert!(
        resolve_wait(
            &observation,
            &WaitRequest {
                turn_id: Some(5),
                ..Default::default()
            }
        )
        .is_none()
    );
    assert!(
        resolve_wait(
            &observation,
            &WaitRequest {
                turn_id: Some(7),
                ..Default::default()
            }
        )
        .is_some()
    );
}

#[tokio::test]
async fn purge_untracked_validates_the_selector_and_returns_the_daemon_report() {
    let (app, _actions, _snapshot_tx, _bundles, mut client_state) = api_app_with_client_state(
        Arc::new(FakeBackend::default()),
        |_| {},
        absent_preferences_path(),
        None,
    );

    async fn post(app: axum::Router, body: serde_json::Value) -> Response {
        app.oneshot(
            bearer(Request::post("/api/v1/checkpoints/purge-untracked"))
                .header(CONTENT_TYPE, "application/json")
                .body(Body::from(body.to_string()))
                .unwrap(),
        )
        .await
        .unwrap()
    }

    for body in [
        serde_json::json!({}),
        serde_json::json!({"all": false}),
        serde_json::json!({"session_id": "session-1", "all": true}),
        serde_json::json!({"session_id": ""}),
        serde_json::json!({"session_id": "", "all": true}),
    ] {
        let response = post(app.clone(), body).await;
        assert_eq!(response.status(), StatusCode::BAD_REQUEST);
        let error = json_body(response).await["error"]
            .as_str()
            .unwrap()
            .to_owned();
        assert!(
            error.contains("name exactly one of session_id or all"),
            "{error}"
        );
    }

    let invalid = post(app.clone(), serde_json::json!({"session_id": "bad id"})).await;
    assert_eq!(invalid.status(), StatusCode::BAD_REQUEST);
    assert!(
        json_body(invalid).await["error"]
            .as_str()
            .unwrap()
            .contains("session ID must be 8-128"),
    );

    let unknown_field = post(
        app.clone(),
        serde_json::json!({"session_id": "session-1", "extra": true}),
    )
    .await;
    assert_eq!(unknown_field.status(), StatusCode::UNPROCESSABLE_ENTITY);

    let anonymous = app
        .clone()
        .oneshot(
            Request::post("/api/v1/checkpoints/purge-untracked")
                .header(CONTENT_TYPE, "application/json")
                .body(Body::from(r#"{"all":true}"#))
                .unwrap(),
        )
        .await
        .unwrap();
    assert_eq!(anonymous.status(), StatusCode::UNAUTHORIZED);

    async fn round_trip(
        app: axum::Router,
        client_state: &mut mpsc::Receiver<PurgeCall>,
        body: serde_json::Value,
        expected: PurgeUntrackedRequest,
        answer: Result<PurgeUntrackedResponse, PurgeUntrackedFailure>,
    ) -> Response {
        let pending = mj_core::runtime::spawn(post(app, body));
        let request = client_state.recv().await.expect("purge request");
        let PurgeCall { request, reply } = request;
        assert_eq!(request, expected);
        reply.send(answer).expect("the handler is still waiting");
        pending.await.unwrap()
    }

    let dry = PurgeUntrackedResponse {
        sessions: vec![PurgeUntrackedSession {
            session_id: "session-1".into(),
            status: PurgeUntrackedStatus::DryRun,
            bytes_reclaimed: 4096,
            reason: None,
            stash_untracked_notes: vec![PurgeUntrackedStashNote {
                repository_id: "project".into(),
                commit: "abcdef".into(),
                message: "WIP notes".into(),
            }],
            warnings: vec!["could not read one stash".into()],
        }],
        total_bytes_reclaimed: 4096,
        dry_run: true,
    };
    let response = round_trip(
        app.clone(),
        &mut client_state,
        serde_json::json!({"session_id": "session-1", "dry_run": true}),
        PurgeUntrackedRequest {
            session_id: Some("session-1".into()),
            all: false,
            dry_run: true,
        },
        Ok(dry.clone()),
    )
    .await;
    assert_eq!(response.status(), StatusCode::OK);
    assert_eq!(
        json_body(response).await,
        serde_json::to_value(&dry).unwrap()
    );

    let live = PurgeUntrackedResponse {
        sessions: vec![
            PurgeUntrackedSession {
                session_id: "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb".into(),
                status: PurgeUntrackedStatus::Purged,
                bytes_reclaimed: 4096,
                reason: None,
                stash_untracked_notes: Vec::new(),
                warnings: Vec::new(),
            },
            PurgeUntrackedSession {
                session_id: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa".into(),
                status: PurgeUntrackedStatus::Skipped,
                bytes_reclaimed: 0,
                reason: Some("lifecycle operation in progress".into()),
                stash_untracked_notes: Vec::new(),
                warnings: Vec::new(),
            },
        ],
        total_bytes_reclaimed: 4096,
        dry_run: false,
    };
    let response = round_trip(
        app.clone(),
        &mut client_state,
        serde_json::json!({"all": true}),
        PurgeUntrackedRequest {
            session_id: None,
            all: true,
            dry_run: false,
        },
        Ok(live.clone()),
    )
    .await;
    assert_eq!(response.status(), StatusCode::OK);
    assert_eq!(
        json_body(response).await,
        serde_json::to_value(&live).unwrap()
    );

    let missing = round_trip(
        app.clone(),
        &mut client_state,
        serde_json::json!({"session_id": "missing01"}),
        PurgeUntrackedRequest {
            session_id: Some("missing01".into()),
            all: false,
            dry_run: false,
        },
        Err(PurgeUntrackedFailure::NotFound(
            "unknown session missing01".into(),
        )),
    )
    .await;
    assert_eq!(missing.status(), StatusCode::NOT_FOUND);
    assert!(
        json_body(missing).await["error"]
            .as_str()
            .unwrap()
            .contains("unknown session missing01")
    );

    let busy = round_trip(
        app.clone(),
        &mut client_state,
        serde_json::json!({"session_id": "busybusy"}),
        PurgeUntrackedRequest {
            session_id: Some("busybusy".into()),
            all: false,
            dry_run: false,
        },
        Err(PurgeUntrackedFailure::Conflict(
            "lifecycle operation in progress for session busybusy".into(),
        )),
    )
    .await;
    assert_eq!(busy.status(), StatusCode::CONFLICT);
    assert!(
        json_body(busy).await["error"]
            .as_str()
            .unwrap()
            .contains("lifecycle operation in progress")
    );

    let dropped = mj_core::runtime::spawn(post(
        app.clone(),
        serde_json::json!({"session_id": "session-1"}),
    ));
    drop(client_state.recv().await.expect("purge request"));
    let dropped = dropped.await.unwrap();
    assert_eq!(dropped.status(), StatusCode::SERVICE_UNAVAILABLE);
    assert_eq!(
        json_body(dropped).await["error"].as_str().unwrap(),
        "the controller is unavailable"
    );
}

#[tokio::test]
async fn tool_call_detail_routes_enforce_auth_and_scope_and_report_full_or_unavailable() {
    use mj_core::transcript::{ToolCallDetailResult, TranscriptBody};
    use serde_json::json;

    let body = TranscriptBody::Tool {
        call: json!({
            "toolCallId": "edit", "title": "Edit", "status": "failed",
            "rawInput": {"path": "project.txt"},
            "rawOutput": {"error": "write failed"},
            "content": [
                {"type": "content", "content": {"type": "text", "text": "tool output"}},
                {"type": "diff", "path": "project.txt", "oldText": "old\n", "newText": "new\n"}
            ]
        })
        .into(),
        terminal_outputs: Vec::new(),
        terminal_refs: Vec::new(),
        presentation: None,
    };
    let full = ToolCallDetailResult::Full { body };
    let unavailable = ToolCallDetailResult::Unavailable {
        summary: None,
        reason: "full tool detail is not stored locally".into(),
    };
    let mut tool_details = FakeToolDetails::new();
    for child in [None, Some("child".to_owned())] {
        for (id, result) in [
            ("tool:edit", full.clone()),
            ("tool:old", unavailable.clone()),
        ] {
            tool_details.insert(("session-1".into(), child.clone(), id.into()), result);
        }
    }
    let (app, _actions, _snapshot_tx, _bundles) = api_app(
        Arc::new(FakeBackend {
            tool_details,
            ..Default::default()
        }),
        |_| {},
    );
    let cookie = login_cookie(&app).await;

    for (route, use_cookie) in [
        ("/api/v1/sessions/session-1/items", false),
        (
            "/api/v1/sessions/session-1/native-agents/child/items",
            false,
        ),
        ("/api/v1/sessions/session-1/items", true),
    ] {
        let edit = format!("{route}/tool%3Aedit/detail");
        let request = |builder: axum::http::request::Builder| {
            app.clone().oneshot(builder.body(Body::empty()).unwrap())
        };
        let response = request(Request::get(&edit)).await.unwrap();
        assert_eq!(response.status(), StatusCode::UNAUTHORIZED, "{route}");
        let authenticated = |path: &str| {
            if use_cookie {
                Request::get(path).header(COOKIE, &cookie)
            } else {
                bearer(Request::get(path))
            }
        };
        let response = request(authenticated(&edit)).await.unwrap();
        assert_eq!(response.status(), StatusCode::OK, "{route}");
        let full = json_body(response).await;
        assert_eq!(full["status"], "full");
        assert_eq!(full["stable_id"], "tool:edit");
        assert_eq!(full["entry"]["tool_input"]["path"], "project.txt");
        assert_eq!(full["entry"]["tool_error"], "write failed");
        assert_eq!(full["entry"]["tool_content"], json!(["tool output"]));
        assert!(full["diffs"][0]["text"].as_str().unwrap().contains("+new"));
        assert_eq!(full["call"]["toolCallId"], "edit");
        assert_eq!(full["body"]["kind"], "tool");

        let response = request(authenticated(&format!("{route}/tool:old/detail")))
            .await
            .unwrap();
        assert_eq!(response.status(), StatusCode::OK, "{route}");
        assert_eq!(
            json_body(response).await,
            json!({
                "status": "unavailable", "stable_id": "tool:old", "summary": null,
                "unavailable_reason": "full tool detail is not stored locally",
            })
        );
        let response = request(authenticated(&format!("{route}/missing/detail")))
            .await
            .unwrap();
        assert_eq!(response.status(), StatusCode::NOT_FOUND, "{route}");
    }

    for path in [
        "/api/v1/sessions/missing/items/tool:edit/detail",
        "/api/v1/sessions/session-1/native-agents/other-child/items/tool:edit/detail",
        "/api/v1/sessions/session-2/native-agents/child/items/tool:edit/detail",
    ] {
        let response = app
            .clone()
            .oneshot(bearer(Request::get(path)).body(Body::empty()).unwrap())
            .await
            .unwrap();
        assert_eq!(response.status(), StatusCode::NOT_FOUND, "{path}");
    }
}

#[tokio::test]
async fn checkout_probe_routes_validate_the_id_and_return_typed_status() {
    let (app, _, _, _) = api_app(Arc::new(FakeBackend::default()), |_| {});
    for (probe, field) in [("working-context", "cwd"), ("git-status", "checkout")] {
        for (id, status) in [
            ("session-1", StatusCode::OK),
            ("missing", StatusCode::NOT_FOUND),
            ("invalid%20id", StatusCode::BAD_REQUEST),
        ] {
            let response = app
                .clone()
                .oneshot(
                    bearer(Request::get(format!("/api/v1/sessions/{id}/{probe}")))
                        .body(Body::empty())
                        .unwrap(),
                )
                .await
                .unwrap();
            assert_eq!(response.status(), status, "{id}/{probe}");
            if status == StatusCode::OK {
                let body = json_body(response).await;
                assert_eq!(body[field], "/remote/project");
                assert_eq!(body["branch"], "detached HEAD");
            }
        }
    }
}

#[tokio::test]
async fn wiki_restore_preserves_legacy_response_and_returns_opted_in_registration() {
    let backend = Arc::new(FakeBackend::default());
    let (mut options, _, _, _, _) =
        api_options_with_client_state(backend.clone(), |_| {}, absent_preferences_path(), None);
    options.set_loopback_token("restore-test-token".into());
    let app = router(options);
    let restore = |body: serde_json::Value| {
        app.clone().oneshot(
            Request::post("/api/v1/wiki/sessions/archive%2Fsession/restore")
                .header(AUTHORIZATION, "Bearer restore-test-token")
                .header(CONTENT_TYPE, "application/json")
                .body(Body::from(body.to_string()))
                .unwrap(),
        )
    };
    let legacy = restore(serde_json::json!({"profile_id":"codex-1","target_id":"raw"}))
        .await
        .unwrap();
    assert_eq!(legacy.status(), StatusCode::CREATED);
    assert_eq!(
        json_body(legacy).await,
        serde_json::json!({"session_id":"session-1"})
    );
    let terminal = restore(serde_json::json!({
        "profile_id":"codex-1",
        "target_id":"podman",
        "include_registration":true,
        "additional_mounts":[{"source":"/host","destination":"/shared","access":"ro"}],
        "resource_allocation":{"kind":"container","cpus":3,"memory_bytes":4096}
    }))
    .await
    .unwrap();
    assert_eq!(terminal.status(), StatusCode::CREATED);
    let body = json_body(terminal).await;
    let legacy: StartSessionResponse = serde_json::from_value(body.clone()).unwrap();
    let terminal: WikiRestoreResponse = serde_json::from_value(body).unwrap();
    let registered = terminal.registered.unwrap();
    assert_eq!(registered.session.id, legacy.session_id);
    assert_eq!(registered.remembered_container_size.unwrap().0, "host-1");
    let requests = backend.wiki_restore_requests.lock().unwrap();
    assert_eq!(requests[1].wiki_id, "archive/session");
    assert_eq!(
        requests[1].additional_mounts[0].destination,
        PathBuf::from("/shared")
    );
    assert_eq!(
        requests[1].resource_allocation,
        Some(mj_core::state::SessionResourceAllocation::Container {
            cpus: 3,
            memory_bytes: 4096,
        })
    );
}

#[tokio::test]
async fn terminal_draft_and_receipt_routes_reject_browser_and_external_bearer_auth() {
    let (mut options, _actions, _snapshots, _bundles, _client_state) =
        api_options_with_client_state(
            Arc::new(FakeBackend::default()),
            |_| {},
            absent_preferences_path(),
            None,
        );
    options.set_loopback_token("terminal-token".into());
    let app = router(options);
    let cookie = login_cookie(&app).await;
    for (method, path, body) in [
        ("GET", "/api/v1/workspaces/drafts", ""),
        ("GET", "/api/v1/drafts/missing", ""),
        (
            "POST",
            "/api/v1/workspaces/sample/drafts/discard",
            r#"{"draft_id":null}"#,
        ),
        (
            "PUT",
            "/api/v1/sessions/session-1/terminal-draft",
            r#"{"client_id":"terminal","owner_pid":42,"revision":1,"draft":{"text":"private"}}"#,
        ),
        (
            "POST",
            "/api/v1/sessions/session-1/read-receipt",
            r#"{"client_id":"terminal","workspace_id":"sample","through":0}"#,
        ),
    ] {
        for (header, value) in [
            (AUTHORIZATION, "Bearer test-api-token"),
            (COOKIE, cookie.as_str()),
        ] {
            let response = app
                .clone()
                .oneshot(
                    Request::builder()
                        .method(method)
                        .uri(path)
                        .header(header, value)
                        .header(CONTENT_TYPE, "application/json")
                        .body(Body::from(body))
                        .unwrap(),
                )
                .await
                .unwrap();
            assert_eq!(response.status(), StatusCode::FORBIDDEN, "{method} {path}");
        }
    }
}

#[tokio::test]
async fn workspace_and_project_mutations_refuse_upgrade_draining() {
    let backend = Arc::new(FakeBackend::default());
    let (app, _actions, _snapshots, mut bundles) = api_app(backend.clone(), |_| {});
    backend.upgrade_gate.begin_draining();
    for (method, path, body) in [
        ("POST", "/api/v1/workspaces", r#"{"name":"After"}"#),
        ("PATCH", "/api/v1/workspaces/sample", r#"{"name":"After"}"#),
        ("POST", "/api/v1/workspaces/sample/touch", ""),
        ("POST", "/api/v1/workspaces/sample/close", ""),
        ("POST", "/api/v1/bundles", r#"{"source":"owner/repo"}"#),
        ("DELETE", "/api/v1/bundles/sample", ""),
        (
            "POST",
            "/api/v1/git-identity",
            r#"{"name":"A User","email":"a@example.com"}"#,
        ),
    ] {
        let response = app
            .clone()
            .oneshot(
                bearer(Request::builder().method(method).uri(path))
                    .header(CONTENT_TYPE, "application/json")
                    .body(Body::from(body))
                    .unwrap(),
            )
            .await
            .unwrap();
        assert_eq!(
            response.status(),
            StatusCode::SERVICE_UNAVAILABLE,
            "{method} {path}"
        );
    }
    let cancel_close = app
        .clone()
        .oneshot(
            bearer(Request::delete("/api/v1/workspaces/sample/close"))
                .body(Body::empty())
                .unwrap(),
        )
        .await
        .unwrap();
    // Cancelling an in-flight close is never refused as a handoff during drain;
    // it reaches the backend (FakeBackend has no active close implementation).
    let cancel_body = json_body(cancel_close).await;
    assert_eq!(cancel_body["code"], serde_json::Value::Null);
    assert_eq!(
        cancel_body["error"],
        "workspace close cancellation is unavailable"
    );
    assert!(matches!(
        bundles.try_recv(),
        Err(mpsc::error::TryRecvError::Empty)
    ));
}

#[tokio::test]
async fn dashboard_routes_enforce_terminal_auth_and_mutations_refuse_drain() {
    let backend = Arc::new(FakeBackend::default());
    let (mut options, _, _, _, _) =
        api_options_with_client_state(backend.clone(), |_| {}, absent_preferences_path(), None);
    options.set_loopback_token("dashboard-test-token".into());
    let app = router(options);
    let cookie = login_cookie(&app).await;
    let cursor = r#"{"cursor":{"incarnation":"test","sequence":0,"alert_sequence":0,"subagent_parents":[]}}"#;
    let terminal_routes = [
        ("POST", "/sessions/session-1/interrupt-all", "", true),
        (
            "POST",
            "/sessions/session-1/commands",
            r#"{"command_id":"id","command":{"type":"clear_queued_prompts"}}"#,
            true,
        ),
        (
            "POST",
            "/sessions/session-1/startup-prompts",
            r#"{"command_id":"id","text":"text","prompt":[],"encoded_draft":"text"}"#,
            true,
        ),
        ("DELETE", "/sessions/session-1/startup-prompts/id", "", true),
        (
            "POST",
            "/sessions/session-1/startup-prompts/outcomes",
            r#"{"command_ids":["id"]}"#,
            false,
        ),
        (
            "POST",
            "/sessions/session-1/elicitations/elicitation-1/respond",
            r#"{"action":"cancel"}"#,
            true,
        ),
        ("POST", "/sessions/session-1/sync", "", true),
        (
            "POST",
            "/sessions/session-1/abandoned-prompts",
            r#"{"bundle_id":"id","text":"draft"}"#,
            true,
        ),
        (
            "POST",
            "/sessions/lifecycle/start",
            r#"{"operation":"force_destroy","options":{"session_id":"session-1"}}"#,
            false,
        ),
        (
            "POST",
            "/sessions/lifecycle/wait",
            r#"{"session_id":"session-1","operation_id":"id"}"#,
            false,
        ),
        ("POST", "/sessions/session-1/create/wait", "", false),
        (
            "POST",
            "/sessions/session-1/lifecycle/suspend-preflight",
            r#"{"dry_run":true,"without_checkpoint":false}"#,
            false,
        ),
        ("POST", "/sessions/session-1/lifecycle/cancel", "", false),
        ("POST", "/sessions/import", "", false),
        (
            "GET",
            "/audio/transcription-available?preferred_profile=codex",
            "",
            false,
        ),
        (
            "POST",
            "/audio/transcribe?preferred_profile=codex",
            "",
            false,
        ),
        (
            "POST",
            "/dashboard/startup",
            r#"{"client_id":"term","workspace_id":"default"}"#,
            false,
        ),
        (
            "POST",
            "/workspaces/layouts",
            r#"{"workspace_ids":["default"]}"#,
            false,
        ),
        ("GET", "/sessions/stored-metadata", "", false),
        (
            "GET",
            "/sessions/session-1/stored-projection-tail?items=5",
            "",
            false,
        ),
        ("GET", "/sessions/session-1/stored-items/item-1", "", false),
        (
            "GET",
            "/sessions/session-1/stored-agent-message?through=12",
            "",
            false,
        ),
        ("GET", "/sessions/session-1/stored-summary", "", false),
        ("POST", "/sessions/session-1/tail", cursor, false),
        ("GET", "/sessions/resume-candidates", "", false),
        ("GET", "/sessions/session-1/record", "", false),
        (
            "GET",
            "/workspaces/default/go-startup?last_session_id=session-1",
            "",
            false,
        ),
        ("GET", "/sessions/text-search?q=text", "", false),
        (
            "GET",
            "/sessions/session-1/native-agents/child/history?full=true&before_position=12&before_id=item-1",
            "",
            false,
        ),
        ("POST", "/terminal-clients/term/attach", "", true),
        ("POST", "/terminal-clients/term/detach", "", true),
        ("PUT", "/ui/sidebar-size", r#"{"size":"standard"}"#, true),
        (
            "PUT",
            "/workspaces/default/pane-sizes",
            r#"{"sizes":{"sessions":"standard","targets":"standard","quota":"standard"}}"#,
            true,
        ),
        (
            "PUT",
            "/workspaces/default/layout",
            r#"{"layout":{"root":{"kind":"pane","id":1},"focus":1,"sessions":{}}}"#,
            true,
        ),
        // Container settings admits the save in the runtime after validation.
        (
            "PUT",
            "/sessions/session-1/container-settings",
            r#"{"resource_allocation":null,"mounts":[],"mount_history":[]}"#,
            false,
        ),
    ];
    let request = |method, path, body, header, value: &str| {
        app.clone().oneshot(
            Request::builder()
                .method(method)
                .uri(format!("/api/v1{path}"))
                .header(header, value)
                .header(CONTENT_TYPE, "application/json")
                .body(Body::from(body))
                .unwrap(),
        )
    };
    backend.upgrade_gate.begin_draining();
    for (method, path, body, checks_admission) in terminal_routes {
        for (header, value) in [
            (AUTHORIZATION, "Bearer test-api-token"),
            (COOKIE, cookie.as_str()),
        ] {
            let response = request(method, path, body, header, value).await.unwrap();
            assert_eq!(response.status(), StatusCode::FORBIDDEN, "{method} {path}");
        }
        if checks_admission {
            let response = request(
                method,
                path,
                body,
                AUTHORIZATION,
                "Bearer dashboard-test-token",
            )
            .await
            .unwrap();
            assert_eq!(
                response.status(),
                StatusCode::SERVICE_UNAVAILABLE,
                "{method} {path}"
            );
            assert_eq!(
                json_body(response).await["code"],
                "daemon_handoff",
                "{method} {path}"
            );
        }
    }
    for (method, path, body) in [
        (
            "POST",
            "/sessions/session-1/notifications/dismiss",
            r#"{"target":{"read_through":12}}"#,
        ),
        ("PUT", "/operator/away", r#"{"away":true}"#),
        ("PUT", "/sessions/session-1/title", r#"{"title":"renamed"}"#),
        (
            "PUT",
            "/sessions/session-1/notifications-ignored",
            r#"{"ignored":true}"#,
        ),
        (
            "PUT",
            "/sessions/session-1/workspace",
            r#"{"workspace_id":"default"}"#,
        ),
    ] {
        let response = request(method, path, body, AUTHORIZATION, "Bearer test-api-token")
            .await
            .unwrap();
        assert_eq!(
            response.status(),
            StatusCode::SERVICE_UNAVAILABLE,
            "{method} {path}"
        );
        assert_eq!(
            json_body(response).await["code"],
            "daemon_handoff",
            "{method} {path}"
        );
    }
}

#[tokio::test]
async fn native_agent_history_full_page_preserves_the_browser_contract_and_cursor() {
    let backend = Arc::new(FakeBackend::default());
    let (mut options, _, _, _, _) =
        api_options_with_client_state(backend.clone(), |_| {}, absent_preferences_path(), None);
    options.set_loopback_token("dashboard-test-token".into());
    let app = router(options);
    let path = "/api/v1/sessions/session-1/native-agents/child/history?before_position=12&before_id=tool%3Aedit";
    let browser = app
        .clone()
        .oneshot(bearer(Request::get(path)).body(Body::empty()).unwrap())
        .await
        .unwrap();
    assert_eq!(browser.status(), StatusCode::OK);
    assert_eq!(
        json_body(browser).await,
        serde_json::json!({
            "generation": 7,
            "items": [],
            "has_more": true,
        })
    );

    let full = app
        .oneshot(
            Request::get(format!("{path}&full=true"))
                .header(AUTHORIZATION, "Bearer dashboard-test-token")
                .body(Body::empty())
                .unwrap(),
        )
        .await
        .unwrap();
    assert_eq!(full.status(), StatusCode::OK);
    let page: mj_core::native_agent::NativeAgentHistoryPage =
        serde_json::from_value(json_body(full).await).unwrap();
    assert_eq!(page.generation_ordinal, 7);
    assert!(page.has_more);
    assert_eq!(
        *backend.native_history_cursors.lock().unwrap(),
        vec![
            Some((12, "tool:edit".into())),
            Some((12, "tool:edit".into())),
        ]
    );
}

#[tokio::test]
async fn suspend_resolve_blockers_endpoint_returns_refreshed_preflight() {
    let (app, _actions, _snapshot, _bundles) = api_app(Arc::new(FakeBackend::default()), |_| {});
    let response = app
        .oneshot(
            bearer(Request::post(
                "/api/v1/sessions/session-1/suspend-resolve-blockers",
            ))
            .body(Body::empty())
            .unwrap(),
        )
        .await
        .unwrap();
    assert_eq!(response.status(), StatusCode::OK);
    let result: mj_core::suspend_consent::ResolveSuspendBlockersResponse =
        serde_json::from_slice(&response.into_body().collect().await.unwrap().to_bytes()).unwrap();
    assert_eq!(result.cleared_hidden_paths, vec!["linked/file"]);
    assert_eq!(result.preflight.session_id, "session-1");
    assert!(!result.preflight.has_blockers());
}

#[tokio::test]
async fn suspend_history_only_accepts_both_http_shapes_and_refuses_conflicting_modes() {
    for payload in [
        r#"{"history_only":true}"#,
        r#"{"suspend_consent":{"history_only":true}}"#,
    ] {
        let (app, mut actions, _snapshot_tx, _bundles) =
            api_app(Arc::new(FakeBackend::default()), |_| {});
        let response = mj_core::runtime::spawn(
            app.oneshot(
                bearer(Request::post("/api/v1/sessions/session-1/suspend"))
                    .header(CONTENT_TYPE, "application/json")
                    .body(Body::from(payload))
                    .unwrap(),
            ),
        );
        let request = actions.recv().await.unwrap();
        assert!(matches!(
            request.action,
            ControllerAction::Suspend {
                history_only: true,
                without_checkpoint: false,
                ..
            }
        ));
        request
            .reply
            .send(super::super::ActionOutcome::accepted())
            .unwrap();
        assert_eq!(
            response.await.unwrap().unwrap().status(),
            StatusCode::ACCEPTED
        );
    }
    let (app, _actions, _snapshot_tx, _bundles) = api_app(Arc::new(FakeBackend::default()), |_| {});
    let response = app
        .oneshot(
            bearer(Request::post("/api/v1/sessions/session-1/suspend"))
                .header(CONTENT_TYPE, "application/json")
                .body(Body::from(
                    r#"{"without_checkpoint":true,"suspend_consent":{"history_only":true}}"#,
                ))
                .unwrap(),
        )
        .await
        .unwrap();
    assert_eq!(response.status(), StatusCode::CONFLICT);
}

#[tokio::test]
async fn cancel_move_reads_body_without_content_type_and_rejects_unreadable_json() {
    let backend = Arc::new(FakeBackend {
        profile_backend: true,
        ..Default::default()
    });
    let (mut options, _actions, _snapshot_tx, _bundles, _client_state) =
        api_options_with_client_state(
            Arc::clone(&backend),
            |_| {},
            absent_preferences_path(),
            None,
        );
    options.set_loopback_token("terminal-token".into());
    let app = router(options);

    // JSON body without Content-Type must still deliver operation_id instead
    // of silently dropping it to None.
    let response = app
        .clone()
        .oneshot(
            Request::post("/api/v1/sessions/session-1/move/cancel")
                .header(AUTHORIZATION, "Bearer terminal-token")
                .body(Body::from(r#"{"operation_id":"move-old"}"#))
                .unwrap(),
        )
        .await
        .unwrap();
    assert_eq!(response.status(), StatusCode::NO_CONTENT);

    // Empty body selects omitted operation_id.
    let response = app
        .clone()
        .oneshot(
            Request::post("/api/v1/sessions/session-1/move/cancel")
                .header(AUTHORIZATION, "Bearer terminal-token")
                .body(Body::empty())
                .unwrap(),
        )
        .await
        .unwrap();
    assert_eq!(response.status(), StatusCode::NO_CONTENT);

    // Unreadable JSON and unknown fields must fail 400 rather than cancelling
    // whichever Move happens to be current.
    for bad_body in ["not-json", r#"{"operationId":"move-old"}"#] {
        let response = app
            .clone()
            .oneshot(
                Request::post("/api/v1/sessions/session-1/move/cancel")
                    .header(AUTHORIZATION, "Bearer terminal-token")
                    .body(Body::from(bad_body))
                    .unwrap(),
            )
            .await
            .unwrap();
        assert_eq!(response.status(), StatusCode::BAD_REQUEST, "{bad_body}");
    }

    assert_eq!(
        *backend.cancel_moves.lock().unwrap(),
        vec![
            ("session-1".to_owned(), Some("move-old".to_owned())),
            ("session-1".to_owned(), None),
        ]
    );
}

#[tokio::test]
async fn quota_preferred_endpoint_dispatches_profile_and_flag_to_setup_backend() {
    let backend = Arc::new(FakeBackend {
        profile_backend: true,
        ..Default::default()
    });
    let (mut options, _actions, _snapshots, _bundles, _client_state) =
        api_options_with_client_state(
            Arc::clone(&backend),
            |_| {},
            absent_preferences_path(),
            None,
        );
    options.set_loopback_token("terminal-token".into());
    let app = router(options);
    for preferred in [true, false] {
        let response = app
            .clone()
            .oneshot(
                Request::post("/api/v1/terminal/quota/preferred")
                    .header(AUTHORIZATION, "Bearer terminal-token")
                    .header(CONTENT_TYPE, "application/json")
                    .body(Body::from(
                        serde_json::json!({
                            "profile_id": "codex",
                            "preferred": preferred,
                        })
                        .to_string(),
                    ))
                    .unwrap(),
            )
            .await
            .unwrap();
        assert_eq!(response.status(), StatusCode::OK);
        assert_eq!(json_body(response).await, serde_json::Value::Null);
    }
    assert_eq!(
        *backend.preferred_profiles.lock().unwrap(),
        [("codex".to_owned(), true), ("codex".to_owned(), false)]
    );
}

fn cleared_context(
    accepted_ordinal: u64,
    outcome: mj_core::event_outcome::CommandResultKind,
    message: Option<&str>,
) -> mj_core::event_outcome::CommandResult {
    mj_core::event_outcome::CommandResult {
        owner: mj_core::event_outcome::CommandOwner::Worker,
        command_id: "api-clear".into(),
        command_kind: "clear_context".into(),
        outcome,
        reason: None,
        message: message.map(str::to_owned),
        related_command_ids: Vec::new(),
        accepted_ordinal: Some(accepted_ordinal),
    }
}

/// A `/clear` completes without leaving a turn outcome, so a wait on the
/// ordinal the relay accepted it at has only the command's own result to answer
/// from. `mj prompt /clear` waits on exactly that ordinal.
// Hard-won: #1768: `mj prompt /clear` hung until its timeout because the clear left no turn outcome.
#[test]
fn a_wait_on_a_cleared_context_answers_from_its_command_result() {
    let request = WaitRequest {
        turn_id: Some(5),
        ..WaitRequest::default()
    };
    let observing = |result: mj_core::event_outcome::CommandResult| WaitObservation {
        last_command_result: Some(result),
        ..idle(None)
    };

    let finished = resolve_wait(
        &observing(cleared_context(
            5,
            mj_core::event_outcome::CommandResultKind::Succeeded,
            None,
        )),
        &request,
    )
    .expect("the clear's own result ends the wait");
    assert_eq!(finished.outcome, WaitOutcome::Finished);
    assert_eq!(finished.turn_id, Some(5));

    let refused = resolve_wait(
        &observing(cleared_context(
            5,
            mj_core::event_outcome::CommandResultKind::Rejected,
            Some("the session is busy"),
        )),
        &request,
    )
    .expect("a refused clear ends the wait");
    assert_eq!(refused.outcome, WaitOutcome::Error);
    assert_eq!(refused.message.as_deref(), Some("the session is busy"));

    // A clear still running has no result, and nothing else answers for it.
    assert_eq!(resolve_wait(&idle(None), &request), None);

    // The clear's own result wins over a later prompt's outcome, which would
    // otherwise be read as the clear's ending.
    let mut later_prompt = observing(cleared_context(
        5,
        mj_core::event_outcome::CommandResultKind::Succeeded,
        None,
    ));
    later_prompt.last_turn_outcome = Some(completed(6, "end_turn"));
    assert_eq!(
        resolve_wait(&later_prompt, &request).unwrap().turn_id,
        Some(5)
    );

    // A result for a different acceptance never answers this wait.
    assert_eq!(
        resolve_wait(
            &observing(cleared_context(
                6,
                mj_core::event_outcome::CommandResultKind::Succeeded,
                None,
            )),
            &request
        ),
        None
    );
}

/// The route has to read the durable result by the ordinal the caller was
/// handed, and stop reading it while that ordinal still names work in flight.
// Hard-won: #1768: `mj prompt /clear` hung until its timeout because the clear left no turn outcome.
#[tokio::test(start_paused = true)]
async fn a_wait_on_a_cleared_context_reads_its_result_by_acceptance_ordinal() {
    let idle_session = |result| {
        Some(TurnState {
            last_command_result: Some(result),
            queued_command_ids: Vec::new(),
            execution: MaterializedExecutionState::Idle,
            active_turn: None,
            last_turn_outcome: None,
        })
    };
    let can_take_prompt = |snapshot: &mut ViewerSnapshot| {
        snapshot.sessions[0].capabilities.prompt = true;
    };
    let wait = |app: axum::Router| async move {
        let response = app
            .oneshot(
                bearer(Request::post("/api/v1/sessions/session-1/wait"))
                    .header(CONTENT_TYPE, "application/json")
                    .body(Body::from(r#"{"turn_id":5,"timeout_secs":2}"#))
                    .unwrap(),
            )
            .await
            .unwrap();
        assert_eq!(response.status(), StatusCode::OK);
        json_body(response).await
    };

    let succeeded = Arc::new(FakeBackend {
        turn_states: Mutex::new(vec![idle_session(cleared_context(
            5,
            mj_core::event_outcome::CommandResultKind::Succeeded,
            None,
        ))]),
        ..FakeBackend::default()
    });
    let (app, _actions, _snapshot_tx, _bundles) = api_app(succeeded, can_take_prompt);
    let body = wait(app).await;
    assert_eq!(body["outcome"], "finished", "{body}");
    assert_eq!(body["turn_id"], 5, "{body}");
    let refused = Arc::new(FakeBackend {
        turn_states: Mutex::new(vec![idle_session(cleared_context(
            5,
            mj_core::event_outcome::CommandResultKind::Rejected,
            Some("the session is busy"),
        ))]),
        ..FakeBackend::default()
    });
    let (app, _actions, _snapshot_tx, _bundles) = api_app(refused, can_take_prompt);
    let body = wait(app).await;
    assert_eq!(body["outcome"], "error", "{body}");
    assert_eq!(body["message"], "the session is busy", "{body}");

    // The ordinal names a turn that is still running, so no result can exist
    // and the wait keeps waiting without reading the event log.
    let running = Arc::new(FakeBackend {
        turn_states: Mutex::new(vec![Some(TurnState {
            last_command_result: None,
            queued_command_ids: Vec::new(),
            execution: MaterializedExecutionState::Running { started_at_ms: 1 },
            active_turn: Some(MaterializedTurn {
                command_id: "api-clear".into(),
                accepted_ordinal: Some(5),
                turn_start_position: 6,
                started_at_ms: 1,
                steered_into: None,
            }),
            last_turn_outcome: None,
        })]),
        ..FakeBackend::default()
    });
    let (app, _actions, _snapshot_tx, _bundles) = api_app(running.clone(), can_take_prompt);
    assert_eq!(wait(app).await["outcome"], "timeout");
}

#[tokio::test]
async fn wait_for_clear_waits_for_live_snapshot_to_reach_completion_frontier() {
    let root = tempfile::tempdir().unwrap();
    let relay = mj_worker::relay::DurableRelay::open(root.path(), "session-1", "1.0.0").unwrap();
    let mut pre_clear = mj_core::state::MaterializedSession::empty("session-1");
    pre_clear.applied_event_ordinal = 5;
    pre_clear.execution = MaterializedExecutionState::Running { started_at_ms: 1 };
    pre_clear.last_turn_outcome = Some(MaterializedTurnOutcome {
        command_id: "prior-prompt".into(),
        accepted_ordinal: Some(1),
        turn_start_position: Some(2),
        completed_ordinal: 3,
        completed_at_ms: 3,
        outcome: TurnOutcomeKind::Completed {
            stop_reason: "end_turn".into(),
        },
        answered_through: None,
        diagnostic: None,
        usage: None,
        work_facts: None,
    });
    let make_view = |materialized: mj_core::state::MaterializedSession,
                     execution: mj_core::relay::RelayExecutionState| {
        let mut operational = relay.operational_state();
        operational.execution = execution;
        mj_client::session::ManagedSessionView {
            attention: Default::default(),
            connected: true,
            connection_generation: 1,
            error: None,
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
        }
    };
    let (live_tx, live_rx) = watch::channel(make_view(
        pre_clear,
        mj_core::relay::RelayExecutionState::Running,
    ));
    let mut cleared = mj_core::event_outcome::CommandResult::worker(
        "api-clear",
        mj_core::relay::RelayCommandKind::ClearContext,
        mj_core::event_outcome::CommandResultKind::Succeeded,
        None,
        None,
    );
    cleared.accepted_ordinal = Some(5);
    let backend = Arc::new(FakeBackend {
        live_view_rx: Some(live_rx),
        ..FakeBackend::default()
    });
    let (app, _actions, _snapshot_tx, _bundles) = api_app(backend.clone(), |snapshot| {
        let session = &mut snapshot.sessions[0];
        session.lifecycle = ViewerLifecycleCategory::Live;
        session.capabilities.prompt = true;
        session.is_idle = false;
        session.chat_phase = crate::server::ViewerChatPhase::Running;
    });

    let mut waiting = spawn_wait(app, r#"{"turn_id":5,"timeout_secs":5}"#);
    assert!(
        tokio::time::timeout(Duration::from_millis(150), &mut waiting)
            .await
            .is_err(),
        "wait must not answer from the sidecar before the live snapshot reaches completed_ordinal"
    );

    let mut post_clear = mj_core::state::MaterializedSession::empty("session-1");
    post_clear.applied_event_ordinal = 6;
    post_clear.execution = MaterializedExecutionState::Idle;
    post_clear.last_command_result = Some(cleared);
    live_tx
        .send(make_view(
            post_clear,
            mj_core::relay::RelayExecutionState::Idle,
        ))
        .unwrap();

    let response = tokio::time::timeout(Duration::from_secs(5), waiting)
        .await
        .expect("wait did not resolve after live snapshot reached completed_ordinal")
        .unwrap()
        .unwrap();
    assert_eq!(response.status(), StatusCode::OK);
    let body = json_body(response).await;
    assert_eq!(body["outcome"], "finished", "{body}");
    assert_eq!(body["turn_id"], 5, "{body}");
    assert!(
        body["next"].is_null(),
        "stale running next state must not leak into the response: {body}"
    );
    assert_eq!(body["session"]["is_idle"], true, "{body}");
    assert_eq!(body["session"]["chat_phase"], "idle", "{body}");
    assert!(
        body["session"]["last_turn_outcome"].is_null(),
        "stale pre-clear last_turn_outcome must not leak into the response: {body}"
    );
}

#[tokio::test]
async fn wait_for_clear_during_reconnect_waits_for_durable_frontier() {
    let prior_prompt = MaterializedTurnOutcome {
        command_id: "prior-prompt".into(),
        accepted_ordinal: Some(1),
        turn_start_position: Some(2),
        completed_ordinal: 3,
        completed_at_ms: 3,
        outcome: TurnOutcomeKind::Completed {
            stop_reason: "end_turn".into(),
        },
        answered_through: None,
        diagnostic: None,
        usage: None,
        work_facts: None,
    };
    let backend = Arc::new(FakeBackend {
        live_view: Some(actor_without_projection()),
        turn_states: Mutex::new(vec![Some(TurnState {
            execution: MaterializedExecutionState::Running { started_at_ms: 1 },
            active_turn: None,
            last_turn_outcome: Some(prior_prompt),
            queued_command_ids: Vec::new(),
            last_command_result: None,
        })]),
        ..FakeBackend::default()
    });
    let (app, _actions, snapshot_tx, _bundles) = api_app(backend.clone(), |snapshot| {
        let session = &mut snapshot.sessions[0];
        session.capabilities.prompt = true;
        session.chat_phase = crate::server::ViewerChatPhase::Running;
        session.activity_state = Some(mj_core::activity::ActivityState::Turn {
            started_at_ms: Some(1),
            last_activity_at_ms: None,
        });
    });
    let mut waiting = spawn_wait(app, r#"{"turn_id":5,"timeout_secs":5}"#);
    assert!(
        tokio::time::timeout(Duration::from_millis(150), &mut waiting)
            .await
            .is_err()
    );
    *backend.turn_states.lock().unwrap() = vec![Some(TurnState {
        execution: MaterializedExecutionState::Idle,
        active_turn: None,
        last_turn_outcome: None,
        queued_command_ids: Vec::new(),
        last_command_result: Some(cleared_context(
            5,
            mj_core::event_outcome::CommandResultKind::Succeeded,
            None,
        )),
    })];
    backend
        .wait_revision
        .fetch_add(1, std::sync::atomic::Ordering::SeqCst);
    snapshot_tx.send_modify(|snapshot| snapshot.revision += 1);
    let response = tokio::time::timeout(Duration::from_secs(5), waiting)
        .await
        .unwrap()
        .unwrap()
        .unwrap();
    assert_eq!(response.status(), StatusCode::OK);
    let body = json_body(response).await;
    assert_eq!(body["outcome"], "finished", "{body}");
    assert_eq!(body["turn_id"], 5, "{body}");
    assert!(body["session"]["last_turn_outcome"].is_null(), "{body}");
    assert_eq!(body["session"]["chat_phase"], "idle", "{body}");
    assert_eq!(
        body["session"]["activity_state"]["state"], "unknown",
        "{body}"
    );
    assert_ne!(body["next"]["state"], "turn", "{body}");
}

#[tokio::test]
async fn wait_preserves_matching_jev_assessment_when_relay_disconnects() {
    use mj_core::assessment::{Action, Status};

    let root = tempfile::tempdir().unwrap();
    let relay = mj_worker::relay::DurableRelay::open(root.path(), "session-1", "1.0.0").unwrap();
    let turn = MaterializedTurnOutcome {
        command_id: "prompt-5".into(),
        accepted_ordinal: Some(5),
        turn_start_position: Some(5),
        completed_ordinal: 6,
        completed_at_ms: 6,
        outcome: TurnOutcomeKind::Completed {
            stop_reason: "end_turn".into(),
        },
        answered_through: None,
        diagnostic: None,
        usage: None,
        work_facts: None,
    };
    let make_disconnected_view = |assessment: mj_core::assessment::TurnAssessment| {
        let mut materialized = mj_core::state::MaterializedSession::empty("session-1");
        materialized.applied_event_ordinal = 6;
        materialized.execution = MaterializedExecutionState::Idle;
        materialized.last_turn_outcome = Some(turn.clone());
        let mut operational = relay.operational_state();
        operational.execution = mj_core::relay::RelayExecutionState::Idle;
        operational.assessment = Some(Arc::new(assessment));
        mj_client::session::ManagedSessionView {
            attention: Default::default(),
            connected: false,
            connection_generation: 1,
            error: Some(mj_client::session::ViewError::Unreachable(
                "disconnected while Jev assessed".into(),
            )),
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
        }
    };

    let (live_tx, live_rx) = watch::channel(make_disconnected_view(assessment_of(
        &turn,
        Status::Pending,
        None,
    )));
    let backend = Arc::new(FakeBackend {
        live_view_rx: Some(live_rx),
        turn_states: Mutex::new(vec![Some(TurnState {
            execution: MaterializedExecutionState::Idle,
            active_turn: None,
            last_turn_outcome: Some(turn.clone()),
            queued_command_ids: Vec::new(),
            last_command_result: None,
        })]),
        summary: Some(TurnSummary {
            turn_number: 1,
            turn_started_at_ms: 1,
            last_changed_at_ms: 6,
            final_message: Some("Which option should I use?".into()),
            tool_calls: 0,
        }),
        ..FakeBackend::default()
    });
    let (app, _actions, _snapshot_tx, _bundles) = api_app(backend, |snapshot| {
        let session = &mut snapshot.sessions[0];
        session.lifecycle = ViewerLifecycleCategory::Live;
        session.capabilities.prompt = true;
    });

    // While disconnected with a pending assessment matching the durable
    // completion, a targeted wait must stay open rather than returning finished.
    let mut waiting = spawn_wait(app, r#"{"turn_id":5,"timeout_secs":5}"#);
    assert!(
        tokio::time::timeout(Duration::from_millis(150), &mut waiting)
            .await
            .is_err(),
        "pending Jev assessment on disconnected snapshot must hold targeted wait"
    );

    // Once the disconnected snapshot carries an AwaitInput verdict for that
    // same completion, the wait answers input_required rather than finished.
    live_tx
        .send(make_disconnected_view(assessment_of(
            &turn,
            Status::Assessed,
            Some(Action::AwaitInput),
        )))
        .unwrap();

    let response = tokio::time::timeout(Duration::from_secs(5), waiting)
        .await
        .expect("wait should resolve once assessment verdict lands")
        .unwrap()
        .unwrap();
    assert_eq!(response.status(), StatusCode::OK);
    let body = json_body(response).await;
    assert_eq!(body["outcome"], "input_required", "{body}");
    assert_eq!(body["turn_id"], 5, "{body}");
}

#[tokio::test]
async fn wait_for_prompt_stays_open_when_relay_disconnects_with_stale_running_snapshot() {
    use mj_core::assessment::{Action, Status};

    let root = tempfile::tempdir().unwrap();
    let relay = mj_worker::relay::DurableRelay::open(root.path(), "session-1", "1.0.0").unwrap();
    let mut running = mj_core::state::MaterializedSession::empty("session-1");
    running.applied_event_ordinal = 5;
    running.execution = MaterializedExecutionState::Running { started_at_ms: 1 };
    running.active_turn = Some(MaterializedTurn {
        command_id: "prompt-5".into(),
        accepted_ordinal: Some(5),
        turn_start_position: 5,
        started_at_ms: 1,
        steered_into: None,
    });
    let mut running_operational = relay.operational_state();
    running_operational.execution = mj_core::relay::RelayExecutionState::Running;
    let completed_turn = MaterializedTurnOutcome {
        command_id: "prompt-5".into(),
        accepted_ordinal: Some(5),
        turn_start_position: Some(5),
        completed_ordinal: 6,
        completed_at_ms: 6,
        outcome: TurnOutcomeKind::Completed {
            stop_reason: "end_turn".into(),
        },
        answered_through: None,
        diagnostic: None,
        usage: None,
        work_facts: None,
    };
    let (live_tx, live_rx) = watch::channel(mj_client::session::ManagedSessionView {
        attention: Default::default(),
        connected: false,
        connection_generation: 1,
        error: Some(mj_client::session::ViewError::Unreachable(
            "disconnected before publishing completion".into(),
        )),
        snapshot: Some(mj_core::state::ManagedSessionSnapshot {
            subagent_requests: Default::default(),
            subagent_completions: Default::default(),
            subagent_peer_accepted_requests: Default::default(),
            subagent_queue_error: None,
            window: mj_core::state::ProjectionWindow::of(&running),
            materialized: running,
            operational: running_operational.into(),
            latest_credential_sync_signal: None,
            worker_build: None,
        }),
    });
    // The committed store already has the prompt completion, but the worker
    // has not published its Jev/retry resolution for it yet.
    let backend = Arc::new(FakeBackend {
        live_view_rx: Some(live_rx),
        turn_states: Mutex::new(vec![Some(TurnState {
            execution: MaterializedExecutionState::Idle,
            active_turn: None,
            last_turn_outcome: Some(completed_turn.clone()),
            queued_command_ids: Vec::new(),
            last_command_result: None,
        })]),
        summary: Some(TurnSummary {
            turn_number: 1,
            turn_started_at_ms: 1,
            last_changed_at_ms: 6,
            final_message: Some("Which option should I use?".into()),
            tool_calls: 0,
        }),
        ..FakeBackend::default()
    });
    let (app, _actions, _snapshot_tx, _bundles) = api_app(backend, |snapshot| {
        let session = &mut snapshot.sessions[0];
        session.lifecycle = ViewerLifecycleCategory::Live;
        session.capabilities.prompt = true;
    });

    let mut waiting = spawn_wait(app, r#"{"turn_id":5,"timeout_secs":5}"#);
    assert!(
        tokio::time::timeout(Duration::from_millis(150), &mut waiting)
            .await
            .is_err(),
        "targeted prompt wait must stay open while disconnected actor retains running snapshot"
    );

    // Upon reconnect, the worker publishes the completion with Jev's AwaitInput
    // verdict, which the wait must answer instead of raw finished.
    let mut completed_materialized = mj_core::state::MaterializedSession::empty("session-1");
    completed_materialized.applied_event_ordinal = 6;
    completed_materialized.execution = MaterializedExecutionState::Idle;
    completed_materialized.last_turn_outcome = Some(completed_turn.clone());
    let mut completed_operational = relay.operational_state();
    completed_operational.execution = mj_core::relay::RelayExecutionState::Idle;
    completed_operational.assessment = Some(Arc::new(assessment_of(
        &completed_turn,
        Status::Assessed,
        Some(Action::AwaitInput),
    )));
    live_tx
        .send(mj_client::session::ManagedSessionView {
            attention: Default::default(),
            connected: true,
            connection_generation: 2,
            error: None,
            snapshot: Some(mj_core::state::ManagedSessionSnapshot {
                subagent_requests: Default::default(),
                subagent_completions: Default::default(),
                subagent_peer_accepted_requests: Default::default(),
                subagent_queue_error: None,
                window: mj_core::state::ProjectionWindow::of(&completed_materialized),
                materialized: completed_materialized,
                operational: completed_operational.into(),
                latest_credential_sync_signal: None,
                worker_build: None,
            }),
        })
        .unwrap();

    let response = tokio::time::timeout(Duration::from_secs(5), waiting)
        .await
        .expect("prompt wait should resolve after reconnect publishes worker verdict")
        .unwrap()
        .unwrap();
    assert_eq!(response.status(), StatusCode::OK);
    let body = json_body(response).await;
    assert_eq!(body["outcome"], "input_required", "{body}");
    assert_eq!(body["turn_id"], 5, "{body}");
}
