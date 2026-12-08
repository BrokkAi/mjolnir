use super::*;
use crate::config::harness_authentication_marker;

fn claude_credentials(expires_at: i64) -> Vec<u8> {
    serde_json::to_vec(&serde_json::json!({
        "claudeAiOauth": {
            "accessToken": "access",
            "refreshToken": "refresh",
            "expiresAt": expires_at,
            "refreshTokenExpiresAt": expires_at + 1_000,
            "scopes": ["user:inference"],
            "subscriptionType": "max",
            "rateLimitTier": "default",
        }
    }))
    .unwrap()
}

/// `exp` of the access token every Codex fixture carries.
const CODEX_FIXTURE_EXPIRY_SECONDS: i64 = 1_785_901_860;

/// A JWT shaped like a Codex access token: header, `exp` claim, and a
/// signature nothing here verifies.
fn codex_access_token(expiry_seconds: i64) -> String {
    use base64::Engine as _;

    let segment = |value: serde_json::Value| {
        base64::engine::general_purpose::URL_SAFE_NO_PAD.encode(serde_json::to_vec(&value).unwrap())
    };
    format!(
        "{}.{}.signature-is-never-checked",
        segment(serde_json::json!({ "alg": "RS256", "typ": "JWT" })),
        segment(serde_json::json!({ "exp": expiry_seconds, "sub": "account" })),
    )
}

fn codex_credentials(last_refresh: &str) -> Vec<u8> {
    serde_json::to_vec(&serde_json::json!({
        "auth_mode": "chatgpt",
        "tokens": {
            "access_token": codex_access_token(CODEX_FIXTURE_EXPIRY_SECONDS),
            "refresh_token": "refresh",
            "id_token": "id",
            "account_id": "account",
        },
        "last_refresh": last_refresh,
    }))
    .unwrap()
}

fn kimi_credentials(expires_at: i64) -> Vec<u8> {
    serde_json::to_vec(&serde_json::json!({
        "access_token": "access",
        "refresh_token": "refresh",
        "expires_at": expires_at,
        "expires_in": 900,
        "scope": "all",
        "token_type": "Bearer",
    }))
    .unwrap()
}

fn grok_credentials(expiries: &[&str]) -> Vec<u8> {
    let grants = expiries
        .iter()
        .enumerate()
        .map(|(index, expires_at)| {
            (
                format!("https://auth.x.ai::grant-{index}"),
                serde_json::json!({
                    "key": "access",
                    "auth_mode": "oidc",
                    "refresh_token": "refresh",
                    "expires_at": expires_at,
                    "oidc_issuer": "https://auth.x.ai",
                }),
            )
        })
        .collect::<serde_json::Map<_, _>>();
    serde_json::to_vec(&serde_json::Value::Object(grants)).unwrap()
}

fn snapshot(fingerprint: &str, freshness: Option<i64>) -> CredentialSnapshot {
    CredentialSnapshot {
        present: true,
        fingerprint: fingerprint.to_owned(),
        freshness_epoch_ms: freshness,
    }
}

#[test]
fn grok_freshness_reads_the_latest_rfc3339_grant_expiry() {
    assert_eq!(
        credential_freshness(
            HarnessKind::Grok,
            &grok_credentials(&["2026-08-17T02:19:01.724226598Z"])
        ),
        Some(1_786_933_141_724)
    );
    // A home may hold several grants; the newest expiry decides freshness.
    assert_eq!(
        credential_freshness(
            HarnessKind::Grok,
            &grok_credentials(&[
                "2026-08-17T02:19:01.724226598Z",
                "2026-08-17T04:19:01.724226598Z",
            ])
        ),
        Some(1_786_940_341_724)
    );
    // Non-UTC offsets normalize to the same instant.
    assert_eq!(
        credential_freshness(
            HarnessKind::Grok,
            &grok_credentials(&["2026-08-16T22:19:01.724226598-04:00"])
        ),
        Some(1_786_933_141_724)
    );
}

// Hard-won: c94c68c0: single-use OAuth refresh tokens made concurrent container turns fail; this checks token-derived expiry used for proactive refresh
#[test]
fn every_harness_reports_expiry_only_where_hel_can_refresh_ahead_of_it() {
    let fixtures = [
        (
            HarnessKind::Claude,
            claude_credentials(1_755_000_000_000),
            Some(1_755_000_000_000),
            Some(1_755_000_000_000),
        ),
        (
            HarnessKind::Codex,
            codex_credentials("2026-08-05T02:51:00.864587231Z"),
            Some(1_785_898_260_864),
            Some(CODEX_FIXTURE_EXPIRY_SECONDS * 1_000),
        ),
        (
            HarnessKind::Kimi,
            kimi_credentials(1_755_000_000),
            Some(1_755_000_000_000),
            Some(1_755_000_000_000),
        ),
        (
            HarnessKind::Grok,
            grok_credentials(&["2026-08-17T02:19:01.724226598Z"]),
            Some(1_786_933_141_724),
            None,
        ),
        // OpenCode's logins live in its database; the staged export orders
        // nothing, even when it carries an OAuth expiry.
        (
            HarnessKind::OpenCode,
            br#"[{"id":"cred_1","integrationID":"anthropic","label":"OAuth","active":true,"value":{"type":"oauth","refresh":"r","access":"a","expires":1756000000000}}]"#.to_vec(),
            None,
            None,
        ),
        (
            HarnessKind::Muse,
            br#"{"schema_version":1,"providers":{"meta":{"access_token":"a","refresh_token":"r","expires_at":1756000000,"mechanism":"oauth"}}}"#.to_vec(),
            Some(1_756_000_000_000),
            Some(1_756_000_000_000),
        ),
        (
            HarnessKind::MuseNative,
            br#"{"schema_version":1,"providers":{"meta":{"access_token":"a","refresh_token":"r","expires_at":1756000000,"mechanism":"oauth"}}}"#.to_vec(),
            Some(1_756_000_000_000),
            Some(1_756_000_000_000),
        ),
        (
            HarnessKind::Antigravity,
            br#"{"token":{"access_token":"a","refresh_token":"r","expiry":"2026-08-17T02:19:01.724226598Z"}}"#.to_vec(),
            Some(1_786_933_141_724),
            None,
        ),
        // DSH has no login; a file in its place orders nothing.
        (
            HarnessKind::Dsh,
            claude_credentials(1_755_000_000_000),
            None,
            None,
        ),
        (
            HarnessKind::Mcode,
            claude_credentials(1_755_000_000_000),
            None,
            None,
        ),
    ];
    for kind in HarnessKind::ALL {
        let (_, bytes, expected_freshness, expected_expiry) = fixtures
            .iter()
            .find(|(fixture, _, _, _)| *fixture == kind)
            .unwrap_or_else(|| panic!("{kind:?} needs a credential fixture"));
        assert_eq!(
            credential_freshness(kind, bytes),
            *expected_freshness,
            "{kind:?} freshness"
        );
        assert_eq!(
            credential_expiry(kind, bytes),
            *expected_expiry,
            "{kind:?} expiry"
        );
    }
}

#[test]
fn unreadable_access_tokens_report_no_expiry() {
    for access_token in [
        serde_json::Value::from("not-a-jwt"),
        serde_json::Value::from("header.not-base64!!.signature"),
        serde_json::Value::from(format!("header.{}.signature", {
            use base64::Engine as _;
            base64::engine::general_purpose::URL_SAFE_NO_PAD.encode(b"{\"sub\":\"only\"}")
        })),
        serde_json::Value::Null,
    ] {
        let bytes = serde_json::to_vec(&serde_json::json!({
            "auth_mode": "chatgpt",
            "tokens": { "access_token": access_token },
            "last_refresh": "2026-08-05T02:51:00.864587231Z",
        }))
        .unwrap();
        assert_eq!(credential_expiry(HarnessKind::Codex, &bytes), None);
    }
    assert_eq!(credential_expiry(HarnessKind::Codex, b"not json"), None);
    assert_eq!(credential_expiry(HarnessKind::Claude, b"{}"), None);
}

#[test]
fn unparseable_credentials_report_no_freshness() {
    for kind in HarnessKind::ALL {
        assert_eq!(credential_freshness(kind, b"not json"), None);
        assert_eq!(credential_freshness(kind, b"{}"), None);
    }
    assert_eq!(
        credential_freshness(HarnessKind::Codex, &codex_credentials("yesterday")),
        None
    );
}

#[test]
fn payload_validation_rejects_empty_oversized_and_malformed_documents() {
    assert!(validate_credential_payload(HarnessKind::Claude, b"").is_err());
    assert!(validate_credential_payload(HarnessKind::Claude, b"not json").is_err());
    assert!(
        validate_credential_payload(HarnessKind::Claude, &vec![b'a'; MAX_CREDENTIAL_BYTES + 1])
            .is_err()
    );
    assert!(validate_credential_payload(HarnessKind::Claude, &claude_credentials(1)).is_ok());
}

#[test]
fn identical_or_absent_copies_need_no_sync() {
    assert_eq!(
        reconcile(&CredentialSnapshot::absent(), &CredentialSnapshot::absent()),
        SyncAction::None
    );
    assert_eq!(
        reconcile(&snapshot("a", Some(2)), &snapshot("a", Some(1))),
        SyncAction::None
    );
}

// Hard-won: 4e5d6566: stale session copies caused live sessions to die after another copy consumed a single-use refresh token
#[test]
fn the_fresher_copy_wins_and_a_known_time_beats_an_unknown_one() {
    assert_eq!(
        reconcile(&snapshot("a", Some(2)), &snapshot("b", Some(1))),
        SyncAction::Push
    );
    assert_eq!(
        reconcile(&snapshot("a", Some(1)), &snapshot("b", Some(2))),
        SyncAction::Pull
    );
    assert_eq!(
        reconcile(&snapshot("a", Some(1)), &snapshot("b", None)),
        SyncAction::Push
    );
    assert_eq!(
        reconcile(&snapshot("a", None), &snapshot("b", Some(1))),
        SyncAction::Pull
    );
}

#[test]
fn differing_copies_without_any_freshness_are_left_alone() {
    assert_eq!(
        reconcile(&snapshot("a", None), &snapshot("b", None)),
        SyncAction::None
    );
    assert_eq!(
        reconcile(&snapshot("a", Some(5)), &snapshot("b", Some(5))),
        SyncAction::None
    );
}

#[test]
fn canonical_write_is_owner_only_and_replaces_the_previous_file() {
    let home = tempfile::tempdir().unwrap();
    let path = harness_authentication_marker(HarnessKind::Kimi, home.path());
    write_credential_file(HarnessKind::Kimi, &path, &kimi_credentials(1)).unwrap();
    write_credential_file(HarnessKind::Kimi, &path, &kimi_credentials(2)).unwrap();
    let (snapshot, bytes) = read_credential_file(HarnessKind::Kimi, &path).unwrap();
    assert!(snapshot.present);
    assert_eq!(bytes, kimi_credentials(2));
    #[cfg(unix)]
    {
        use std::os::unix::fs::PermissionsExt;
        let mode = std::fs::metadata(&path).unwrap().permissions().mode();
        assert_eq!(mode & 0o777, 0o600);
    }
}

#[cfg(unix)]
#[test]
fn canonical_write_refuses_a_symlinked_destination() {
    let home = tempfile::tempdir().unwrap();
    let elsewhere = home.path().join("elsewhere.json");
    std::fs::write(&elsewhere, b"{}").unwrap();
    let path = home.path().join("auth.json");
    std::os::unix::fs::symlink(&elsewhere, &path).unwrap();
    let error = write_credential_file(
        HarnessKind::Codex,
        &path,
        &codex_credentials("2026-01-01T00:00:00Z"),
    )
    .unwrap_err();
    assert!(error.to_string().contains("symbolic link"));
    assert_eq!(std::fs::read(&elsewhere).unwrap(), b"{}");
}

#[test]
fn a_missing_credential_file_reads_as_an_absent_snapshot() {
    let home = tempfile::tempdir().unwrap();
    let path = harness_authentication_marker(HarnessKind::Codex, home.path());
    let (snapshot, bytes) = read_credential_file(HarnessKind::Codex, &path).unwrap();
    assert!(!snapshot.present);
    assert!(bytes.is_empty());
}

#[test]
fn auth_failure_phrases_match_and_near_misses_do_not() {
    // Hard-won: #1508: Codex ACP session-load refusals bypassed login classification.
    assert!(auth_failure_signature(
        HarnessKind::Codex,
        r#"ACP protocol failed: Internal error: "load ACP session 01a1c46e-48d2-7ef0-a803-ce37deb2e2d8: Internal error: {\"details\": \"workspace routing discovery unauthorized (401)\"}""#
    ));
    assert!(auth_failure_signature(
        HarnessKind::Claude,
        "Error: OAuth session expired and could not be refreshed"
    ));
    assert!(auth_failure_signature(
        HarnessKind::Codex,
        "{\"error\":{\"type\":\"authentication_error\"}}"
    ));
    assert!(auth_failure_signature(
        HarnessKind::Kimi,
        "invalid_grant: refresh token rejected"
    ));
    assert!(auth_failure_signature(
        HarnessKind::Kimi,
        "OAuthUnauthorizedError: The provided authorization grant is invalid"
    ));
    assert!(auth_failure_signature(
        HarnessKind::Codex,
        "error=INVALID_GRANT"
    ));
    assert!(!auth_failure_signature(
        HarnessKind::Claude,
        "the OAuth session expired last week, but we refreshed it"
    ));
    assert!(!auth_failure_signature(
        HarnessKind::Claude,
        "authentication succeeded"
    ));
    assert!(!auth_failure_signature(
        HarnessKind::Codex,
        "docs_src/authentication_error_status_code/tutorial001_an_py310.py"
    ));
    assert!(!auth_failure_signature(
        HarnessKind::Codex,
        "someauthentication_error"
    ));
    assert!(!auth_failure_signature(
        HarnessKind::Codex,
        "invalid_grant_result"
    ));
}

/// R14-1: when its refresh token is rejected, Codex fails the prompt with
/// this error (reverify-14 cli/011, cli/013). Neither its sentence nor its
/// `codexErrorInfo` counted as an auth failure, so no credential
/// reconciliation ran and no `mj login` notice appeared.
// Hard-won: 1fb50fe0: R14-1 Codex refresh refusals skipped credential reconciliation and produced a duplicate unreadable warning
#[test]
fn a_codex_refresh_failure_is_an_auth_failure() {
    const SENTENCE: &str =
        "Your access token could not be refreshed. Please log out and sign in again.";
    let event = |observation| RelayEvent {
        format: crate::relay::RELAY_EVENT_FORMAT_V1,
        ordinal: 1,
        previous_digest: crate::relay::RELAY_EVENT_GENESIS_DIGEST.into(),
        digest: "a".repeat(64),
        recorded_at_ms: 1,
        command_id: None,
        observation,
    };
    let failed_turn = |data: serde_json::Value| {
        let error = agent_client_protocol::Error::internal_error().data(data);
        event(RelayObservation::CommandCompleted {
            barrier_command_id: None,
            command: None,
            command_id: "prompt-1".into(),
            outcome: crate::relay::RelayCommandOutcome::Prompt {
                work_facts: None,
                stop_reason: "error".into(),
                diagnostic: Some(crate::diagnostic::TurnDiagnostic::from_acp(&error)),
                usage: None,
            },
        })
    };

    assert!(auth_failure_signature(HarnessKind::Codex, SENTENCE));
    // The turn that failed this way reports it, whether or not a warning
    // repeats the sentence.
    assert_eq!(
        relay_event_credential_sync_reason(&failed_turn(serde_json::json!({
            "message": SENTENCE,
            "codexErrorInfo": "unauthorized"
        }))),
        Some(CredentialSyncReason::AuthenticationFailure)
    );
    // The error kind alone is enough when Codex words the sentence
    // differently.
    assert_eq!(
        relay_event_credential_sync_reason(&failed_turn(serde_json::json!({
            "message": "Your session ended.",
            "codexErrorInfo": "unauthorized"
        }))),
        Some(CredentialSyncReason::AuthenticationFailure)
    );

    // Near misses: agent prose about an HTTP 401, another thing that could
    // not be refreshed, and a turn that failed for another reason.
    assert!(!auth_failure_signature(
        HarnessKind::Codex,
        "The endpoint returns 401 Unauthorized until the header is set."
    ));
    assert!(!auth_failure_signature(
        HarnessKind::Codex,
        "The page could not be refreshed."
    ));
    assert_eq!(
        relay_event_credential_sync_reason(&failed_turn(serde_json::json!({
            "codexErrorInfo": "responseStreamDisconnected"
        }))),
        None
    );
    assert_eq!(
        relay_event_credential_sync_reason(&failed_turn(serde_json::json!({
            "message": "You’ve hit your usage limit.",
            "codexErrorInfo": "usageLimitExceeded"
        }))),
        None
    );
}

#[test]
fn only_harness_observations_request_credential_sync() {
    use agent_client_protocol::v1::schema::{
        ContentBlock, ContentChunk, SessionUpdate, ToolCall, ToolCallUpdate, ToolCallUpdateFields,
    };

    let event = |observation| RelayEvent {
        format: crate::relay::RELAY_EVENT_FORMAT_V1,
        ordinal: 1,
        previous_digest: crate::relay::RELAY_EVENT_GENESIS_DIGEST.into(),
        digest: "a".repeat(64),
        recorded_at_ms: 1,
        command_id: None,
        observation,
    };
    assert!(events_report_auth_failure(
        HarnessKind::Claude,
        &[event(RelayObservation::Warning {
            message: "OAuth session expired and could not be refreshed".into(),
        })]
    ));
    assert!(events_report_auth_failure(
        HarnessKind::Claude,
        &[event(RelayObservation::SessionUpdate {
            update: Box::new(SessionUpdate::AgentMessageChunk(ContentChunk::new(
                ContentBlock::from("Please run /login to continue"),
            ))),
        })]
    ));
    assert!(events_report_auth_failure(
        HarnessKind::Codex,
        &[event(RelayObservation::Warning {
            message: format!("{}: codex", crate::acp::PROMPT_AUTH_REQUIRED_MARKER),
        })]
    ));

    let observed_false_positive =
        "docs_src/authentication_error_status_code/tutorial001_an_py310.py";
    assert!(!events_report_auth_failure(
        HarnessKind::Codex,
        &[
            event(RelayObservation::SessionUpdate {
                update: Box::new(SessionUpdate::ToolCallUpdate(ToolCallUpdate::new(
                    "call-1",
                    ToolCallUpdateFields::new().title(observed_false_positive),
                ))),
            }),
            event(RelayObservation::SessionUpdate {
                update: Box::new(SessionUpdate::ToolCall(ToolCall::new(
                    "call-2",
                    observed_false_positive,
                ))),
            }),
            event(RelayObservation::SessionUpdate {
                update: Box::new(SessionUpdate::AgentThoughtChunk(ContentChunk::new(
                    ContentBlock::from(observed_false_positive),
                ))),
            }),
            event(RelayObservation::SessionUpdate {
                update: Box::new(SessionUpdate::UserMessageChunk(ContentChunk::new(
                    ContentBlock::from("explain authentication_error"),
                ))),
            }),
            event(RelayObservation::TerminalOutput {
                terminal_id: "terminal-1".into(),
                output: observed_false_positive.into(),
                truncated: false,
                exit_code: Some(0),
                signal: None,
            }),
        ]
    ));
    assert!(!events_report_auth_failure(
        HarnessKind::Claude,
        &[event(RelayObservation::CommandInterrupted {
            continuation_id: None,
            reason: None,
            command_id: "command-1".into(),
            command: crate::relay::RelayCommandKind::Prompt,
            message: "invalid_grant".into(),
        })]
    ));
    assert!(!events_report_auth_failure(
        HarnessKind::Claude,
        &[event(RelayObservation::CommandQueued {
            command_id: "command-1".into(),
            command: crate::relay::RelayCommand::Prompt {
                prompt: vec![ContentBlock::from("explain invalid_grant")],
            },
            created_at_ms: 1,
            insert_at_front: false,
        })]
    ));
    assert_eq!(
        relay_event_credential_sync_reason(&event(RelayObservation::Warning {
            message: crate::acp::PROMPT_EMPTY_RESPONSE_MARKER.into(),
        })),
        Some(CredentialSyncReason::EmptyPromptResponse)
    );
}

/// A bridge that sends typed failures reports a rejected login outside a
/// turn as an `access` record, not as text a signature could match.
#[test]
fn a_typed_login_failure_record_asks_for_a_credential_sync() {
    let event = |observation| RelayEvent {
        format: crate::relay::RELAY_EVENT_FORMAT_V1,
        ordinal: 1,
        previous_digest: crate::relay::RELAY_EVENT_GENESIS_DIGEST.into(),
        digest: "a".repeat(64),
        recorded_at_ms: 1,
        command_id: None,
        observation,
    };
    let record = |category: &str, title: &str| {
        let meta = serde_json::json!({"jetbrains": {"air": {"version": 1, "sessionFailure": {
            "id": "session:error:1", "revision": 1, "category": category,
            "severity": "error", "title": title, "actions": []}}}});
        event(RelayObservation::SessionUpdate {
            update: Box::new(
                agent_client_protocol::v1::schema::SessionUpdate::SessionInfoUpdate(
                    agent_client_protocol::v1::schema::SessionInfoUpdate::new()
                        .meta(meta.as_object().cloned()),
                ),
            ),
        })
    };
    assert_eq!(
        relay_event_credential_sync_reason(&record("access", "Sign in again.")),
        Some(CredentialSyncReason::AuthenticationFailure)
    );
    assert_eq!(
        relay_event_credential_sync_reason(&record("service", "Codex is overloaded.")),
        None
    );
}

#[test]
fn an_api_key_profile_reports_that_it_has_no_interactive_login() {
    let home = tempfile::tempdir().expect("temporary home");
    std::fs::write(
        home.path().join("config.toml"),
        "model_provider = \"zai\"\n\
         [model_providers.zai]\n\
         base_url = \"https://api.z.ai/api/v1\"\n\
         env_key = \"ZAI_API_KEY\"\n\
         wire_api = \"responses\"\n",
    )
    .expect("write config");
    let profile = HarnessProfile {
        environment: [("ZAI_API_KEY".to_owned(), "key".to_owned())]
            .into_iter()
            .collect(),
        ..HarnessProfile::new(HarnessKind::Codex, home.path().to_path_buf())
    };
    let error = login_command(&profile)
        .expect_err("API-key profiles have no login")
        .to_string();
    assert!(error.contains("ZAI_API_KEY"), "{error}");
}

#[test]
fn a_queued_periodic_sync_is_not_queued_twice() {
    let mut queue = VecDeque::new();
    enqueue(
        &mut queue,
        SyncTrigger {
            profile_id: "work".into(),
            cause: None,
        },
    );
    enqueue(
        &mut queue,
        SyncTrigger {
            profile_id: "work".into(),
            cause: None,
        },
    );
    enqueue(
        &mut queue,
        SyncTrigger {
            profile_id: "work".into(),
            cause: Some(CredentialSyncCause {
                session_id: "session".into(),
                ordinal: 1,
                reason: CredentialSyncReason::EmptyPromptResponse,
                login_fingerprint: None,
            }),
        },
    );
    assert_eq!(queue.len(), 2);
    assert_eq!(
        queue[1]
            .cause
            .as_ref()
            .map(|cause| cause.session_id.as_str()),
        Some("session")
    );
}

#[cfg(unix)]
#[test]
fn github_tokens_are_validated_fingerprinted_and_removed_safely() {
    use std::os::unix::fs::PermissionsExt;

    assert!(validate_github_token(b"").is_err());
    assert!(validate_github_token(b"contains whitespace").is_err());
    assert!(validate_github_token(&vec![b'x'; MAX_GITHUB_TOKEN_BYTES + 1]).is_err());

    let root = tempfile::tempdir().unwrap();
    let path = root.path().join("github-token");
    let installed = write_github_token(&path, b"controller-token").unwrap();
    assert_eq!(installed, GithubTokenSnapshot::of("controller-token"));
    assert_eq!(
        std::fs::metadata(&path).unwrap().permissions().mode() & 0o777,
        0o600
    );
    let (state, token) = read_github_token(&path).unwrap();
    assert_eq!(state, installed);
    assert_eq!(token.as_deref(), Some("controller-token"));

    remove_github_token(&path).unwrap();
    remove_github_token(&path).unwrap();
    assert_eq!(
        read_github_token(&path).unwrap().0,
        GithubTokenSnapshot::absent()
    );
}

#[cfg(unix)]
#[test]
fn claude_setup_tokens_round_trip_through_an_owner_only_profile_directory() {
    use std::os::unix::fs::PermissionsExt;

    assert!(validate_claude_oauth_token(b"").is_err());
    assert!(validate_claude_oauth_token(b"contains whitespace").is_err());
    assert!(validate_claude_oauth_token(&vec![b'x'; MAX_CLAUDE_OAUTH_TOKEN_BYTES + 1]).is_err());

    let root = tempfile::tempdir().unwrap();
    let directory = root.path().join("profiles/claude");
    let path = directory.join("claude-oauth-token");
    assert_eq!(read_claude_oauth_token(&path).unwrap(), None);

    write_claude_oauth_token(&path, b"sk-ant-oat01-example\n").unwrap();

    assert_eq!(
        read_claude_oauth_token(&path).unwrap().as_deref(),
        Some("sk-ant-oat01-example")
    );
    assert_eq!(
        std::fs::metadata(&path).unwrap().permissions().mode() & 0o777,
        0o600
    );
    assert_eq!(
        std::fs::metadata(&directory).unwrap().permissions().mode() & 0o777,
        0o700
    );

    // Rotating the token replaces the file in place.
    write_claude_oauth_token(&path, b"sk-ant-oat01-second").unwrap();
    assert_eq!(
        read_claude_oauth_token(&path).unwrap().as_deref(),
        Some("sk-ant-oat01-second")
    );
}

#[cfg(unix)]
#[test]
fn claude_setup_token_reads_and_writes_refuse_symlink_destinations() {
    let root = tempfile::tempdir().unwrap();
    let elsewhere = root.path().join("elsewhere");
    std::fs::write(&elsewhere, b"keep").unwrap();
    let path = root.path().join("claude-oauth-token");
    std::os::unix::fs::symlink(&elsewhere, &path).unwrap();

    assert!(write_claude_oauth_token(&path, b"sk-ant-oat01-example").is_err());
    assert!(read_claude_oauth_token(&path).is_err());
    assert_eq!(std::fs::read(&elsewhere).unwrap(), b"keep");
}

#[test]
fn a_profile_setup_token_lives_beside_the_configuration_not_in_the_profile_home() {
    let path = claude_oauth_token_path("claude-max");
    assert!(path.ends_with("profiles/claude-max/claude-oauth-token"));
    assert!(path.starts_with(crate::config::ConfigLayout::current().root()));
}

#[cfg(unix)]
#[test]
fn github_token_install_and_remove_refuse_symlink_destinations() {
    let root = tempfile::tempdir().unwrap();
    let elsewhere = root.path().join("elsewhere");
    std::fs::write(&elsewhere, b"keep").unwrap();
    let path = root.path().join("github-token");
    std::os::unix::fs::symlink(&elsewhere, &path).unwrap();

    assert!(write_github_token(&path, b"controller-token").is_err());
    assert!(remove_github_token(&path).is_err());
    assert_eq!(std::fs::read(&elsewhere).unwrap(), b"keep");
}

/// #1160: after the first child of a profile failed to sign in, ten more
/// children were spawned on it and died the same way. A sync that answers an
/// auth failure with nothing fresher to push shows the profile's own login is
/// the one refused, and it stays refused until the login file changes.
// Hard-won: 1b077959: ten more children reused a profile after its login had already been refused
#[test]
fn a_refused_login_is_known_until_the_login_file_changes() {
    let home = tempfile::tempdir().unwrap();
    let marker = harness_authentication_marker(HarnessKind::Codex, home.path());
    std::fs::write(&marker, codex_credentials("2026-09-25T20:00:00.000Z")).unwrap();
    let profile = HarnessProfile {
        ..HarnessProfile::new(HarnessKind::Codex, home.path().to_path_buf())
    };
    let result = |reason, outcomes: Vec<CredentialSyncOutcome>, failure: Option<&str>| {
        CredentialSyncResult {
            profile_id: "codex4".into(),
            trigger: Some(CredentialSyncCause {
                session_id: "child-1".into(),
                ordinal: 1,
                reason,
                login_fingerprint: None,
            }),
            failure: failure.map(str::to_owned),
            outcomes,
            partial: false,
        }
    };
    let matched = read_credential_file(HarnessKind::Codex, &marker).unwrap().0;
    let reached = |outcome: Result<Vec<CredentialSyncAction>, String>| {
        vec![CredentialSyncOutcome {
            unchanged_login: Some(matched.clone()),
            current_access_token: None,
            session_id: "child-1".into(),
            outcome,
            step_failures: Vec::new(),
        }]
    };
    let pushed = || reached(Ok(vec![CredentialSyncAction::Pushed]));
    // The session was reconciled, and its copy already matched the profile's.
    let nothing_pushed = || reached(Ok(vec![CredentialSyncAction::SkillsPushed]));

    let mut rejected = RejectedLogins::default();
    // A fresher login was pushed to the session: the profile's own is fine.
    rejected.observe(
        &result(CredentialSyncReason::AuthenticationFailure, pushed(), None),
        &profile,
    );
    assert_eq!(rejected.refusal("codex4"), None);
    // The sync failed, or never reached the session, so it compared nothing.
    rejected.observe(
        &result(
            CredentialSyncReason::AuthenticationFailure,
            Vec::new(),
            Some("sync task stopped"),
        ),
        &profile,
    );
    rejected.observe(
        &result(
            CredentialSyncReason::AuthenticationFailure,
            reached(Err("worker unreachable".into())),
            None,
        ),
        &profile,
    );
    rejected.observe(
        &result(
            CredentialSyncReason::AuthenticationFailure,
            Vec::new(),
            None,
        ),
        &profile,
    );
    // The session's whole sync failed (its connection) although an AWS result
    // was merged beside it: nothing was compared either.
    rejected.observe(
        &result(
            CredentialSyncReason::AuthenticationFailure,
            vec![CredentialSyncOutcome {
                unchanged_login: Some(matched.clone()),
                current_access_token: None,
                session_id: "child-1".into(),
                outcome: Ok(vec![CredentialSyncAction::SkillsPushed]),
                step_failures: vec![StepFailure {
                    step: SyncStep::Session,
                    detail: "worker unreachable".into(),
                }],
            }],
            None,
        ),
        &profile,
    );
    assert_eq!(rejected.refusal("codex4"), None);
    // An empty answer is not an auth failure.
    rejected.observe(
        &result(
            CredentialSyncReason::EmptyPromptResponse,
            nothing_pushed(),
            None,
        ),
        &profile,
    );
    assert_eq!(rejected.refusal("codex4"), None);

    // Nothing fresher to push: the profile's login is the one refused.
    rejected.observe(
        &result(
            CredentialSyncReason::AuthenticationFailure,
            nothing_pushed(),
            None,
        ),
        &profile,
    );
    assert_eq!(
        rejected.refusal("codex4").as_deref(),
        Some(
            "the provider refused this login (not a task error); it stays unavailable until repaired with `mj login --profile codex4`, then spawn again"
        )
    );
    assert_eq!(rejected.refusal("codex3"), None);

    // `mj login` rewrites the file.
    std::fs::write(&marker, codex_credentials("2026-09-25T22:49:05.000Z")).unwrap();
    assert_eq!(rejected.refusal("codex4"), None);

    // A profile that signs in with an API key has no login to redo.
    let provider = tempfile::tempdir().unwrap();
    std::fs::write(
        provider.path().join("config.toml"),
        "model_provider = \"zai\"\n[model_providers.zai]\nbase_url = \"https://api.z.ai/api/v1\"\nenv_key = \"ZAI_API_KEY\"\nwire_api = \"responses\"\n",
    )
    .unwrap();
    let api_key = HarnessProfile {
        home: provider.path().to_path_buf(),
        ..profile
    };
    let mut rejected = RejectedLogins::default();
    rejected.observe(
        &result(
            CredentialSyncReason::AuthenticationFailure,
            nothing_pushed(),
            None,
        ),
        &api_key,
    );
    assert_eq!(rejected.refusal("codex4"), None);
}

// Hard-won: #1547: a delayed auth signal marked a renewed Claude login refused.
#[test]
fn a_claude_refusal_is_recorded_for_the_failed_token_only_while_it_is_current() {
    let home = tempfile::tempdir().unwrap();
    let marker = harness_authentication_marker(HarnessKind::Claude, home.path());
    let login = |token: &str| {
        serde_json::to_vec(&serde_json::json!({
            "claudeAiOauth": {"accessToken": token, "expiresAt": 1}
        }))
        .unwrap()
    };
    let fingerprint = |token: &str| claude_access_token_fingerprint(&login(token)).unwrap();
    std::fs::write(&marker, login("renewed")).unwrap();
    let profile = HarnessProfile::new(HarnessKind::Claude, home.path().to_owned());
    // What a sync of the failed session saw: its copy already equals the
    // profile's, so there is nothing to push.
    let observed = |failed: Option<&str>| {
        let (snapshot, bytes) = read_credential_file(HarnessKind::Claude, &marker).unwrap();
        CredentialSyncResult {
            profile_id: "claude6".into(),
            trigger: Some(CredentialSyncCause {
                session_id: "child".into(),
                ordinal: 1,
                reason: CredentialSyncReason::AuthenticationFailure,
                login_fingerprint: failed.map(fingerprint),
            }),
            failure: None,
            partial: false,
            outcomes: vec![CredentialSyncOutcome {
                session_id: "child".into(),
                current_access_token: claude_access_token_fingerprint(&bytes),
                unchanged_login: Some(snapshot),
                outcome: Ok(Vec::new()),
                step_failures: Vec::new(),
            }],
        }
    };
    let mut rejected = RejectedLogins::default();
    // The turn failed on a token that was renewed before the sync ran.
    let stale = observed(Some("revoked"));
    assert_eq!(
        stale.authentication_verdict(),
        Some(AuthenticationVerdict::LoginRenewed)
    );
    rejected.observe(&stale, &profile);
    assert_eq!(rejected.refusal("claude6"), None);
    // A failure that names no token proves nothing about the current login.
    rejected.observe(&observed(None), &profile);
    assert_eq!(rejected.refusal("claude6"), None);

    // The current token itself was refused.
    rejected.observe(&observed(Some("renewed")), &profile);
    assert!(rejected.refusal("claude6").is_some());
    // A later renewal ends it without anything else being recorded.
    std::fs::write(&marker, login("renewed again")).unwrap();
    assert_eq!(rejected.refusal("claude6"), None);
    // A late signal for the first refused token does not bring it back.
    rejected.observe(&observed(Some("renewed")), &profile);
    assert_eq!(rejected.refusal("claude6"), None);
}

// Hard-won: #1485: observing an old failed sync marked a refreshed host login refused.
#[test]
fn a_refused_login_observation_cannot_reject_a_later_host_refresh() {
    let home = tempfile::tempdir().unwrap();
    let marker = harness_authentication_marker(HarnessKind::Codex, home.path());
    let previous = codex_credentials("2026-09-25T20:00:00.000Z");
    std::fs::write(&marker, &previous).unwrap();
    let observed = CredentialSnapshot::of(HarnessKind::Codex, &previous);
    let result = CredentialSyncResult {
        profile_id: "codex4".into(),
        trigger: Some(CredentialSyncCause {
            session_id: "failed-session".into(),
            ordinal: 1,
            reason: CredentialSyncReason::AuthenticationFailure,
            login_fingerprint: None,
        }),
        failure: None,
        partial: false,
        outcomes: vec![CredentialSyncOutcome {
            session_id: "failed-session".into(),
            current_access_token: None,
            unchanged_login: Some(observed),
            outcome: Ok(Vec::new()),
            step_failures: Vec::new(),
        }],
    };
    // The host refreshes after the sync made its observation, before delivery.
    std::fs::write(&marker, codex_credentials("2026-09-25T22:49:05.000Z")).unwrap();
    let profile = HarnessProfile::new(HarnessKind::Codex, home.path().to_owned());
    let mut rejected = RejectedLogins::default();
    rejected.observe(&result, &profile);
    assert_eq!(rejected.refusal("codex4"), None);
}

/// #1132: Kimi's refusal of its stored OAuth token, as its journal states it:
/// the turn's error message, and the agent's error line with the error name.
/// A sub-agent child whose turn failed this way failed on its login.
// Hard-won: 8d4f80ad: Kimi journalled an OAuth refusal but Mjolnir reported prompt_unanswered and suggested resending
#[test]
fn a_kimi_token_refusal_is_an_auth_failure() {
    const MESSAGE: &str = "Stored token for \"kimi-code\" was rejected; re-login required.";
    assert!(auth_failure_signature(HarnessKind::Kimi, MESSAGE));
    assert!(auth_failure_signature(
        HarnessKind::Kimi,
        &format!("OAuthUnauthorizedError: {MESSAGE}")
    ));
    let diagnostic = crate::diagnostic::TurnDiagnostic::from_provider(&serde_json::json!({
        "code": "internal",
        "message": MESSAGE,
        "name": "OAuthUnauthorizedError",
        "retryable": false,
    }))
    .unwrap();
    assert!(turn_diagnostic_reports_auth_failure(&diagnostic));
    let turn = crate::state::MaterializedTurnOutcome {
        work_facts: None,
        answered_through: None,
        diagnostic: Some(diagnostic),
        usage: None,
        command_id: "prompt-1".into(),
        accepted_ordinal: Some(1),
        turn_start_position: Some(1),
        completed_ordinal: 2,
        completed_at_ms: 2,
        outcome: crate::state::TurnOutcomeKind::Completed {
            stop_reason: "error".into(),
        },
    };
    assert!(crate::subagent::turn_failed_on_login(&turn));
    assert!(!auth_failure_signature(
        HarnessKind::Kimi,
        "The token was rejected by the linter; see the log."
    ));
}

/// A Claude login with the given expiry whose refresh token is `refresh`, or
/// none, as a harness copy holds it.
fn claude_login(expires_at: i64, refresh: Option<&str>) -> Vec<u8> {
    let mut json: serde_json::Value =
        serde_json::from_slice(&claude_credentials(expires_at)).unwrap();
    let oauth = json["claudeAiOauth"].as_object_mut().unwrap();
    match refresh {
        Some(token) => oauth.insert("refreshToken".into(), token.into()),
        None => oauth.remove("refreshToken"),
    };
    serde_json::to_vec(&json).unwrap()
}

#[test]
fn a_claude_harness_copy_omits_the_refresh_token_and_nothing_else() {
    let host = claude_login(1_000, Some("host-refresh"));
    let copy = credential_copy_for_harness(HarnessKind::Claude, &host);
    let json: serde_json::Value = serde_json::from_slice(&copy).unwrap();
    assert!(
        !json["claudeAiOauth"]
            .as_object()
            .unwrap()
            .contains_key("refreshToken")
    );
    assert_eq!(json["claudeAiOauth"]["accessToken"], "access");
    assert_eq!(json["claudeAiOauth"]["expiresAt"], 1_000);
    assert_eq!(json["claudeAiOauth"]["scopes"][0], "user:inference");
    // The copy is stable, so equal inputs have equal fingerprints.
    assert_eq!(
        copy,
        credential_copy_for_harness(HarnessKind::Claude, &host)
    );

    // `""` means "login ended" to Claude Code, so it is never written, and an
    // existing one is not turned into a missing key.
    let ended = claude_login(1_000, Some(""));
    assert_eq!(
        credential_copy_for_harness(HarnessKind::Claude, &ended).as_ref(),
        ended.as_slice()
    );
    // Other harnesses and unreadable documents keep their bytes.
    let codex = codex_credentials("2026-01-01T00:00:00Z");
    assert_eq!(
        credential_copy_for_harness(HarnessKind::Codex, &codex).as_ref(),
        codex.as_slice()
    );
    assert_eq!(
        credential_copy_for_harness(HarnessKind::Claude, b"synthetic credentials").as_ref(),
        b"synthetic credentials"
    );
}

/// #1490: a copy without the refresh token never takes the profile's login
/// from it, however late it expires, and a copy staged before that rule, which
/// still holds the refresh token, is replaced at the same expiry.
#[tokio::test]
async fn claude_installs_never_drop_the_hosts_refresh_token_and_converge_copies() {
    let directory = tempfile::tempdir().unwrap();
    let host = directory.path().join("host/.credentials.json");
    let session = directory.path().join("session/.credentials.json");
    for path in [&host, &session] {
        std::fs::create_dir_all(path.parent().unwrap()).unwrap();
    }
    let with_token = claude_login(1_000, Some("host-refresh"));
    let stripped = credential_copy_for_harness(HarnessKind::Claude, &with_token).into_owned();
    std::fs::write(&host, &with_token).unwrap();

    // (b) A later-expiring copy without the token does not replace the host.
    let later_stripped = claude_login(9_000, None);
    let outcome = install_credentials_if_newer(HarnessKind::Claude, &host, &later_stripped)
        .await
        .unwrap();
    assert!(!outcome.installed);
    assert_eq!(std::fs::read(&host).unwrap(), with_token);
    // A later copy that carries its own login does.
    let own_login = claude_login(9_000, Some("session-refresh"));
    assert!(
        install_credentials_if_newer(HarnessKind::Claude, &host, &own_login)
            .await
            .unwrap()
            .installed
    );
    std::fs::write(&host, &with_token).unwrap();
    // A host without a login (after a logout) is not handed a stripped copy
    // nothing can renew; a copy with its own login still signs it in.
    let signed_out = directory.path().join("signed-out/.credentials.json");
    let outcome = install_credentials_if_newer(HarnessKind::Claude, &signed_out, &later_stripped)
        .await
        .unwrap();
    assert!(!outcome.installed);
    assert!(!signed_out.exists());
    assert!(
        install_credentials_if_newer(HarnessKind::Claude, &signed_out, &own_login)
            .await
            .unwrap()
            .installed
    );

    // (a) A copy holding the host's refresh token at the same expiry is
    // replaced by the stripped copy, but only under the session-copy rule.
    std::fs::write(&session, &with_token).unwrap();
    assert!(
        !install_credentials_if_newer(HarnessKind::Claude, &session, &stripped)
            .await
            .unwrap()
            .installed
    );
    let outcome = install_session_credentials(HarnessKind::Claude, &session, &stripped)
        .await
        .unwrap();
    assert!(outcome.installed);
    assert_eq!(std::fs::read(&session).unwrap(), stripped);

    // An older delivery never replaces a copy that expires later (it may be a
    // login of its own that the daemon has yet to pull), nor does a delivery
    // that carries a token at the same expiry.
    let newer_own = claude_login(2_000, Some("session-refresh"));
    std::fs::write(&session, &newer_own).unwrap();
    for incoming in [&stripped, &with_token] {
        assert!(
            !install_session_credentials(HarnessKind::Claude, &session, incoming)
                .await
                .unwrap()
                .installed
        );
        assert_eq!(std::fs::read(&session).unwrap(), newer_own);
    }
}

// Hard-won: d633dfdbd: signing in a custom Antigravity home used the default account.
#[cfg(unix)]
#[test]
fn antigravity_login_keeps_the_default_account_untouched() {
    use std::os::unix::fs::PermissionsExt;
    let root = tempfile::tempdir().unwrap();
    let default = root.path().join(".gemini");
    let selected = root.path().join("other Google account");
    let marker = HarnessKind::Antigravity.credential_file_name();
    std::fs::create_dir_all(default.join("antigravity-cli")).unwrap();
    std::fs::write(default.join(marker), b"default-account").unwrap();
    let shim = root.path().join("agy");
    // A CLI-side fake uses agy's documented argument, and otherwise its
    // default home; the Mjolnir-only environment variable cannot select it.
    std::fs::write(
        &shim,
        r#"#!/bin/sh
selected="$HOME/.gemini"
while [ "$#" -gt 0 ]; do
    case "$1" in --gemini-dir) shift; selected="$1" ;; esac
    shift
done
mkdir -p "$selected/antigravity-cli"
printf signed-in > "$selected/antigravity-cli/antigravity-oauth-token"
"#,
    )
    .unwrap();
    std::fs::set_permissions(&shim, std::fs::Permissions::from_mode(0o755)).unwrap();
    let profile = HarnessProfile::new(HarnessKind::Antigravity, selected.clone());
    let (program, args) = login_command(&profile).unwrap();
    let status = std::process::Command::new(root.path().join(program))
        .args(args)
        .env("HOME", root.path())
        .status()
        .unwrap();
    assert!(status.success());
    assert_eq!(
        std::fs::read(default.join(marker)).unwrap(),
        b"default-account"
    );
    assert_eq!(std::fs::read(selected.join(marker)).unwrap(), b"signed-in");
}

// Hard-won: #1581: registration could restore Pending after the worker's matching report.
#[test]
fn delivery_registration_consumes_a_matching_held_login_in_either_order() {
    let target = CredentialSyncTarget {
        session_id: "child".into(),
        profile_id: "helper".into(),
        harness: HarnessKind::Claude,
        profile_home: "profile".into(),
        skill_sources: crate::skills::SkillSources::for_home("profile"),
        aws_credentials: None,
        skips_login_file_sync: false,
        sync_github_token: false,
        github: Default::default(),
        skills_scope: crate::skills::SkillsScope::Localhost,
        spec: crate::targets::CommandSpec::new("unused", Vec::<String>::new()),
    };
    let current = "renewed";
    for report_first in [false, true] {
        let mut rejected = RejectedLogins::default();
        let profile = &target.profile_id;
        let session = &target.session_id;
        rejected.observe_worker(
            profile,
            session,
            Some(WorkerPublication::new(Some("old"), None, 0)),
        );
        if report_first {
            // Reproduce the order in which publication won the old race.
            // There is no second worker report to undo registration.
            rejected.observe_worker(
                profile,
                session,
                Some(WorkerPublication::new(Some(current), None, 0)),
            );
        }
        rejected.start_delivery(&PassTarget::unpublished(&target), current);
        if !report_first {
            assert_eq!(
                rejected.delivery_state(profile, session),
                Some(LoginDeliveryState::Pending)
            );
            rejected.observe_worker(
                profile,
                session,
                Some(WorkerPublication::new(Some(current), None, 0)),
            );
        }
        assert_eq!(
            rejected.held_login_fingerprint(profile, session),
            Some(current)
        );
        assert!(matches!(
            rejected.delivery_state(profile, session),
            Some(LoginDeliveryState::Concluded { .. })
        ));
        // A later attempt after the actor retires needs fresh evidence.
        rejected.retain_held_logins(|_| false);
        rejected.start_delivery(&PassTarget::unpublished(&target), current);
        assert_eq!(
            rejected.delivery_state(profile, session),
            Some(LoginDeliveryState::Pending)
        );
    }
}

fn delivery_target(profile: &str, home: &str, skips_login: bool) -> CredentialSyncTarget {
    CredentialSyncTarget {
        session_id: "child".into(),
        profile_id: profile.into(),
        harness: HarnessKind::Claude,
        profile_home: home.into(),
        skill_sources: crate::skills::SkillSources::for_home(home),
        aws_credentials: None,
        skips_login_file_sync: skips_login,
        sync_github_token: false,
        github: Default::default(),
        skills_scope: crate::skills::SkillsScope::Localhost,
        spec: crate::targets::CommandSpec::new("unused", Vec::<String>::new()),
    }
}

// A session's delivery entry belongs to the pass whose target and generation the
// one consumed publication says are the session's. A pass of an older generation,
// even for a target that has the same value again, changes nothing; a pass of the
// current generation replaces an entry of a profile the session has left; and a
// pass concludes only its own entry, keeping what the entry saved.
#[test]
fn a_delivery_entry_changes_only_for_the_pass_that_owns_it() {
    let old = delivery_target("old", "old-home", false);
    let new = delivery_target("new", "new-home", true);
    let mut rejected = RejectedLogins::default();
    let first = rejected.consume_targets(vec![old.clone()]);
    let stale = first.pass_target_of(&old);
    rejected.start_delivery(&stale, "renewed");
    let current = |rejected: &RejectedLogins| rejected.delivery_state("old", "child");
    assert_eq!(current(&rejected), Some(LoginDeliveryState::Pending));
    // The worker rejects the install: the entry saves what it read back.
    let read_back = CredentialSnapshot::of(HarnessKind::Claude, &claude_login_with_token("kept"));
    rejected.conclude_delivery(
        &stale,
        "renewed",
        LoginDeliveryState::Concluded {
            reason: "rejected".into(),
        },
        Some(read_back.clone()),
    );
    assert!(rejected.delivery_mismatch(&old, "renewed", &read_back));
    // An unreadable login ends the entry and keeps the mismatch.
    rejected.end_delivery(&stale, None, "profile has no current readable login".into());
    assert!(rejected.delivery_mismatch(&old, "renewed", &read_back));

    // The session moves to a profile that takes no login; the new profile's pass
    // settles the entry. The old pass, now stale, can no longer touch it.
    let second = rejected.consume_targets(vec![new.clone()]);
    let fresh = second.pass_target_of(&new);
    assert!(fresh.generation > stale.generation);
    rejected.settle_delivery(&fresh, "not an eligible login target".into());
    assert_eq!(
        current(&rejected),
        None,
        "the old profile's wait has no entry"
    );
    rejected.start_delivery(&stale, "renewed");
    rejected.settle_delivery(&stale, "stale".into());
    rejected.end_delivery(&stale, None, "stale".into());
    rejected.conclude_delivery(&stale, "renewed", LoginDeliveryState::Pending, None);
    assert_eq!(current(&rejected), None);
    assert_eq!(
        rejected.delivery_state("new", "child"),
        Some(LoginDeliveryState::Concluded {
            reason: "not an eligible login target".into()
        })
    );

    // The session leaves and comes back to the old target: the same value, a
    // newer generation. The first pass is still stale.
    rejected.consume_targets(vec![]);
    let third = rejected.consume_targets(vec![old.clone()]);
    let back = third.pass_target_of(&old);
    assert!(back.generation > stale.generation);
    rejected.start_delivery(&stale, "renewed");
    assert_eq!(current(&rejected), None);
    rejected.start_delivery(&back, "renewed");
    assert_eq!(current(&rejected), Some(LoginDeliveryState::Pending));

    // A publication that leaves a session's target unchanged keeps its
    // generation, so a pass in flight for it stays current.
    let again = rejected.consume_targets(vec![old.clone()]);
    assert_eq!(again.pass_target_of(&old).generation, back.generation);

    // The session was left out of a publication and came back with the same
    // target, at a new generation, while its entry is the old pass's and still
    // pending. A pass that cannot read the login registers first, and the wait
    // on the old entry ends.
    let mut rejected = RejectedLogins::default();
    let before = rejected.consume_targets(vec![old.clone()]);
    let pass = before.pass_target_of(&old);
    rejected.start_delivery(&pass, "renewed");
    assert_eq!(current(&rejected), Some(LoginDeliveryState::Pending));
    rejected.consume_targets(vec![]);
    let returned = rejected.consume_targets(vec![old.clone()]);
    let pass = returned.pass_target_of(&old);
    rejected.end_delivery(&pass, None, "refused: not the pass's own entry".into());
    assert_eq!(current(&rejected), Some(LoginDeliveryState::Pending));
    rejected.unreadable_delivery(&pass, "profile has no current readable login".into());
    assert_eq!(
        current(&rejected),
        Some(LoginDeliveryState::Concluded {
            reason: "profile has no current readable login".into()
        })
    );

    // A worker's rejection is a fact about one login on one target, not about
    // the entry. It survives the session leaving the list and coming back at a
    // new generation, and goes when the login changes.
    let mut rejected = RejectedLogins::default();
    let before = rejected.consume_targets(vec![old.clone()]);
    let pass = before.pass_target_of(&old);
    rejected.start_delivery(&pass, "renewed");
    rejected.conclude_delivery(
        &pass,
        "renewed",
        LoginDeliveryState::Concluded {
            reason: "rejected".into(),
        },
        Some(read_back.clone()),
    );
    rejected.consume_targets(vec![]);
    let returned = rejected.consume_targets(vec![old.clone()]);
    let back = returned.pass_target_of(&old);
    assert!(back.generation > pass.generation);
    rejected.start_delivery(&back, "renewed");
    assert!(rejected.delivery_mismatch(&old, "renewed", &read_back));
    assert_eq!(
        current(&rejected),
        Some(LoginDeliveryState::Concluded {
            reason: "rejected".into()
        }),
        "the entry follows the new generation and keeps its state"
    );
    // The returned pass owns the entry: it can conclude it.
    rejected.end_delivery(&back, None, "ended".into());
    assert_eq!(
        current(&rejected),
        Some(LoginDeliveryState::Concluded {
            reason: "ended".into()
        })
    );
    // A different login ends the rejection.
    rejected.start_delivery(&back, "next login");
    assert!(!rejected.delivery_mismatch(&old, "renewed", &read_back));
    assert!(!rejected.delivery_mismatch(&old, "next login", &read_back));

    // The worker's reply to an install in flight arrives after the session left
    // and came back unchanged and the returning pass registered its new
    // generation. The delivery status is the returning pass's, so the old pass
    // does not write it; the rejection is about the login and the target, so it
    // is kept. The same holds when the reply arrives while the session is out of
    // the list, and a session that now has another target keeps nothing.
    let in_flight = |returns_before_reply: bool| {
        let mut rejected = RejectedLogins::default();
        let before = rejected.consume_targets(vec![old.clone()]);
        let pass = before.pass_target_of(&old);
        rejected.start_delivery(&pass, "renewed");
        rejected.consume_targets(vec![]);
        if returns_before_reply {
            let returned = rejected.consume_targets(vec![old.clone()]);
            rejected.start_delivery(&returned.pass_target_of(&old), "renewed");
        }
        let concluded = LoginDeliveryState::Concluded {
            reason: "rejected".into(),
        };
        rejected.conclude_delivery(&pass, "renewed", concluded, Some(read_back.clone()));
        if !returns_before_reply {
            let returned = rejected.consume_targets(vec![old.clone()]);
            rejected.start_delivery(&returned.pass_target_of(&old), "renewed");
        }
        rejected
    };
    for returns_before_reply in [true, false] {
        let rejected = in_flight(returns_before_reply);
        assert!(rejected.delivery_mismatch(&old, "renewed", &read_back));
        assert_eq!(
            rejected.delivery_state("old", "child"),
            Some(if returns_before_reply {
                // The entry is the returning pass's, which the old pass cannot
                // conclude.
                LoginDeliveryState::Pending
            } else {
                LoginDeliveryState::Concluded {
                    reason: "rejected".into(),
                }
            })
        );
    }
    let mut retargeted = RejectedLogins::default();
    let before = retargeted.consume_targets(vec![old.clone()]);
    let pass = before.pass_target_of(&old);
    retargeted.consume_targets(vec![new.clone()]);
    retargeted.conclude_delivery(
        &pass,
        "renewed",
        LoginDeliveryState::Pending,
        Some(read_back.clone()),
    );
    assert!(!retargeted.delivery_mismatch(&old, "renewed", &read_back));
}

fn claude_login_with_token(token: &str) -> Vec<u8> {
    serde_json::to_vec(&serde_json::json!({
        "claudeAiOauth": {
            "accessToken": token,
            "refreshToken": "refresh",
            "expiresAt": 4_000_000_000_000_i64,
        }
    }))
    .unwrap()
}

// Hard-won: #1600: a failure during a renewal was judged against the login being replaced and called refused
// Hard-won: #1600: a failure during a renewal was judged against the login being replaced and called refused
#[tokio::test(flavor = "multi_thread")]
async fn a_rejected_login_is_judged_against_the_login_the_renewer_writes() {
    let home = tempfile::tempdir().expect("temporary home");
    let store = crate::config::HarnessLoginStore::File {
        marker: harness_authentication_marker(HarnessKind::Claude, home.path()),
    };
    let crate::config::HarnessLoginStore::File { marker } = &store else {
        unreachable!()
    };
    std::fs::write(marker, claude_login_with_token("old")).unwrap();
    let rejected = claude_access_token_fingerprint(&claude_login_with_token("old")).unwrap();
    // The decision: is the rejected token still the file's current one?
    let decide = |wait: Duration| {
        let (store, marker, rejected) = (store.clone(), marker.clone(), rejected.clone());
        async move {
            read_login_under_native_lock(HarnessKind::Claude, &store.clone(), wait, move || {
                match LoginFingerprint::read_file(HarnessKind::Claude, &marker) {
                    Ok(Some(LoginFingerprint::AccessToken(current))) => Some(current == rejected),
                    _ => None,
                }
            })
            .await
            .flatten()
        }
    };

    // Another daemon is renewing: it holds the native lock until the new
    // login is written.
    let renewer = CredentialWriteGuard::acquire(HarnessKind::Claude, marker)
        .await
        .unwrap();
    // While the lock is held, the answer is unknown, not "refused".
    assert_eq!(decide(Duration::from_millis(200)).await, None);
    let decision = crate::runtime::spawn(decide(Duration::from_secs(10)));
    tokio::time::sleep(Duration::from_millis(300)).await;
    std::fs::write(marker, claude_login_with_token("new")).unwrap();
    drop(renewer);

    assert_eq!(decision.await.unwrap(), Some(false));
}

#[test]
fn copied_login_with_a_non_directory_parent_is_absent() {
    let root = tempfile::tempdir().unwrap();
    std::fs::write(
        root.path().join("credentials"),
        "malformed credential directory",
    )
    .unwrap();
    assert!(
        read_copied_login(HarnessKind::Kimi, root.path())
            .unwrap()
            .is_none()
    );
    assert!(
        read_copied_login(HarnessKind::Kimi, &root.path().join("credentials"))
            .unwrap()
            .is_none()
    );
}

#[cfg(windows)]
#[test]
fn github_credentials_are_removed_without_case_sensitivity() {
    let mut environment = std::collections::BTreeMap::from([
        ("gh_token".to_owned(), "secret".to_owned()),
        ("Gh_Enterprise_Token".to_owned(), "secret".to_owned()),
        ("github_enterprise_token".to_owned(), "secret".to_owned()),
        ("keep".to_owned(), "value".to_owned()),
    ]);
    super::remove_github_authentication_environment(&mut environment);
    assert_eq!(environment.len(), 1);
    assert_eq!(environment["keep"], "value");
}

// A FIFO at a credential path, or a link to one, would block an ordinary read
// until a writer connected, while the caller held lifecycle admission.
#[cfg(unix)]
#[test]
fn a_fifo_or_a_link_to_one_at_a_credential_path_is_refused_without_blocking() {
    let root = tempfile::tempdir().unwrap();
    let pipe = root.path().join("auth.json");
    let name = std::ffi::CString::new(pipe.to_str().unwrap()).unwrap();
    // SAFETY: `name` is a valid NUL-terminated path for the call.
    assert_eq!(unsafe { libc::mkfifo(name.as_ptr(), 0o600) }, 0);
    let link = root.path().join("link.json");
    std::os::unix::fs::symlink(&pipe, &link).unwrap();
    let (done, finished) = std::sync::mpsc::channel();
    std::thread::spawn(move || {
        let refused = [pipe, link].map(|path| {
            read_credential_file(HarnessKind::Codex, &path)
                .map(|_| ())
                .map_err(|error| format!("{error:#}"))
        });
        let _ = done.send(refused);
    });
    let refused = finished
        .recv_timeout(Duration::from_secs(10))
        .expect("a credential read blocked on a FIFO");
    for result in refused {
        let error = result.expect_err("a FIFO is not a credential file");
        assert!(error.contains("not a regular file"), "{error}");
    }
}
