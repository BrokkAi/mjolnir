use super::*;
use axum::body::Bytes;
use axum::extract::State;
use axum::http::{HeaderMap, StatusCode};
use axum::routing::{get, post};
use axum::{Json, Router};
use mj_core::retry_after::parse_retry_after;
use std::sync::{Arc, Mutex};

fn zai_profile(home: &Path, base_url: &str) -> HarnessProfile {
    std::fs::write(
        home.join("config.toml"),
        format!(
            "model_provider = \"zai\"\n\
             [model_providers.zai]\n\
             base_url = \"{base_url}\"\n\
             env_key = \"ZAI_API_KEY\"\n\
             wire_api = \"responses\"\n"
        ),
    )
    .unwrap();
    HarnessProfile {
        third_party_models: true,
        enabled: true,
        kind: HarnessKind::Codex,
        home: home.to_path_buf(),
        environment: [("ZAI_API_KEY".to_owned(), "coding-plan-key".to_owned())]
            .into_iter()
            .collect(),
        context_window_bytes: None,
        models: Default::default(),
        legacy_subagents: Default::default(),
        guardian_review_model: None,
        codex_profile: None,
        legacy_muse_auto_review: None,
        load_balancing_may_consume_credits: false,
        claude_permission_mode: None,
        mjolnir_guardian: true,
        aws: None,
    }
}

#[test]
fn an_inline_token_provider_credential_does_not_become_native_openai() {
    let home = tempfile::tempdir().unwrap();
    let mut profile = zai_profile(home.path(), "https://example.invalid/v1");
    let path = home.path().join("config.toml");
    let config = std::fs::read_to_string(&path).unwrap().replace(
        "env_key = \"ZAI_API_KEY\"",
        "experimental_bearer_token = \"inline-key\"",
    );
    std::fs::write(path, config).unwrap();
    profile.environment.clear();
    let request = QuotaRefreshRequest::for_profile("custom", &profile, home.path().to_owned());
    assert!(
        matches!(
            &request.codex_source,
            CodexQuotaSource::Provider(provider) if provider.api_key == "inline-key"
        ),
        "the inline token authorizes the provider's own quota work, not Codex's OpenAI login"
    );
}

// Hard-won: Ollama and keyless custom Codex profiles showed the ChatGPT account's quota
#[tokio::test]
async fn a_provider_without_a_readable_key_never_reads_the_chatgpt_quota() {
    let home = tempfile::tempdir().unwrap();
    let mut keyless = zai_profile(home.path(), "https://openrouter.invalid/api/v1");
    keyless.environment.clear();
    let ollama_home = tempfile::tempdir().unwrap();
    std::fs::write(
        ollama_home.path().join("config.toml"),
        "model_provider = \"ollama\"\n",
    )
    .unwrap();
    let ollama = HarnessProfile {
        home: ollama_home.path().to_path_buf(),
        ..keyless.clone()
    };
    for (id, profile) in [("keyless", keyless), ("ollama", ollama)] {
        let request = QuotaRefreshRequest::for_profile(id, &profile, home.path().to_path_buf());
        assert!(
            matches!(request.codex_source, CodexQuotaSource::UsagePriced { .. }),
            "{id}: {:?}",
            request.codex_source
        );
        let mut before_the_fix = request.clone();
        before_the_fix.codex_source = CodexQuotaSource::ChatGptLogin;
        assert_ne!(
            request.cache_identity(),
            before_the_fix.cache_identity(),
            "{id}: a ChatGPT report stored for this profile must not be reused"
        );
        // A ChatGPT probe would start a Codex app-server here and fail.
        let (outcome, _) = refresh_profile_with_cache_root(request, None, None).await;
        assert!(
            outcome.report.is_usage_priced(),
            "{id}: {:?}",
            outcome.report
        );
    }
}

// Hard-won: 6f73fe58: usage-billed custom providers were incorrectly shown as unavailable
#[tokio::test]
async fn a_provider_without_a_quota_endpoint_reports_usage_pricing() {
    let home = tempfile::tempdir().unwrap();
    let request = QuotaRefreshRequest::for_profile(
        "other",
        &zai_profile(home.path(), "https://example.invalid/v1"),
        home.path().to_path_buf(),
    );
    let (outcome, _) = refresh_profile_with_cache_root(request, None, None).await;
    assert_eq!(outcome.report.error, None);
    assert!(outcome.report.windows.is_empty());
    assert!(outcome.report.is_usage_priced());
    assert_eq!(outcome.report.compact(), API_LABEL);
}

// Hard-won: bd326e2b: Bedrock Claude probed subscription quota despite using AWS credentials.
#[tokio::test]
async fn bedrock_claude_reports_usage_pricing_without_an_oauth_login() {
    let home = tempfile::tempdir().unwrap();
    let profile: HarnessProfile = serde_json::from_value(serde_json::json!({
        "kind": "claude",
        "home": home.path(),
        "environment": {
            "CLAUDE_CODE_USE_BEDROCK": "1",
            "PATH": home.path(),
        },
    }))
    .unwrap();
    let request =
        QuotaRefreshRequest::for_profile("aws-model", &profile, home.path().to_path_buf());
    let (outcome, client) = refresh_profile_with_cache_root(request, None, None).await;

    assert_eq!(outcome.report.profile_id, "aws-model");
    assert_eq!(outcome.report.harness, HarnessKind::Claude);
    assert_eq!(outcome.report.error, None);
    assert!(outcome.report.windows.is_empty());
    assert!(outcome.report.is_usage_priced());
    assert_eq!(outcome.report.compact(), API_LABEL);
    assert!(!outcome.credentials_changed);
    assert!(client.is_none());
}

#[test]
fn golden_quota_compact_row() {
    use std::fmt::Write as _;

    fn window(label: &str, remaining: u8, resets: Option<&str>, epoch: Option<i64>) -> QuotaWindow {
        QuotaWindow {
            label: label.into(),
            remaining_percent: Some(remaining),
            duration_seconds: None,
            model_scope: None,
            used: None,
            limit: None,
            resets: resets.map(str::to_owned),
            resets_at_epoch_seconds: epoch,
        }
    }
    fn report(
        profile_id: &str,
        harness: HarnessKind,
        windows: Vec<QuotaWindow>,
        error: Option<&str>,
    ) -> ProfileQuota {
        ProfileQuota {
            account_identity_hash: None,

            paid_credits: None,
            monthly_price_usd: None,
            banked_resets: None,
            profile_id: profile_id.into(),
            harness,
            windows,
            extra: None,
            error: error.map(str::to_owned),
            refreshed_at_epoch_seconds: 0,
            rate_limited_until_epoch_seconds: None,
            next_check_at_epoch_seconds: None,
        }
    }
    fn row(report: &ProfileQuota) -> String {
        format!(
            "{} | {} | error: {}",
            report.profile_id,
            report.compact(),
            report.error_label().unwrap_or_else(|| "none".into())
        )
    }

    let mut out = String::new();
    let ordinary = report(
        "codex-1",
        HarnessKind::Codex,
        vec![window("5H", 70, Some("10:00 Jun 17"), Some(14_400))],
        None,
    );
    writeln!(out, "=== reset and healthy usage (1 profile row) ===").unwrap();
    writeln!(out, "{}", row(&ordinary)).unwrap();

    let expired = report(
        "claude2",
        HarnessKind::Claude,
        vec![],
        Some(claude_usage::LOGIN_EXPIRED),
    );
    writeln!(out, "=== expired login (1 profile row) ===").unwrap();
    writeln!(out, "{}", row(&expired)).unwrap();

    let unavailable = report(
        "claude2",
        HarnessKind::Claude,
        vec![],
        Some("query Claude usage: HTTP 429"),
    );
    writeln!(out, "=== other provider error (1 profile row) ===").unwrap();
    writeln!(out, "{}", row(&unavailable)).unwrap();

    let shared_reset = report(
        "codex-1",
        HarnessKind::Codex,
        vec![
            window("5H", 70, Some("10:00 Jun 17"), Some(14_400)),
            window("Week", 55, Some("10:00 Jun 17"), Some(14_400)),
        ],
        None,
    );
    writeln!(out, "=== shared reset (1 profile row) ===").unwrap();
    writeln!(out, "{}", row(&shared_reset)).unwrap();

    let exhausted = report(
        "claude",
        HarnessKind::Claude,
        vec![
            window("5H", 100, None, None),
            window("Week", 0, Some("03:59 Aug 14"), None),
        ],
        None,
    );
    writeln!(out, "=== exhausted weekly window (1 profile row) ===").unwrap();
    writeln!(out, "{}", row(&exhausted)).unwrap();

    writeln!(
        out,
        "=== weekly and monthly long windows (2 profile rows) ==="
    )
    .unwrap();
    for label in ["Week", "Month"] {
        let monthly = report(
            "grok",
            HarnessKind::Grok,
            vec![window(label, 60, None, None)],
            None,
        );
        writeln!(
            out,
            "{} | long-window: {}",
            row(&monthly),
            monthly.weekly_window().unwrap().label
        )
        .unwrap();
    }

    let kimi = report(
        "kimi",
        HarnessKind::Kimi,
        vec![
            QuotaWindow {
                label: "Week".into(),
                remaining_percent: Some(94),
                duration_seconds: None,
                model_scope: None,
                used: Some(6),
                limit: Some(100),
                resets: Some("12:22 Aug 18".into()),
                resets_at_epoch_seconds: Some(604_800),
            },
            QuotaWindow {
                label: "5H".into(),
                remaining_percent: Some(97),
                duration_seconds: None,
                model_scope: None,
                used: Some(3),
                limit: Some(100),
                resets: Some("10:22 Aug 13".into()),
                resets_at_epoch_seconds: Some(18_000),
            },
        ],
        None,
    );
    writeln!(out, "=== sustainable Kimi pace (1 profile row) ===").unwrap();
    writeln!(out, "{}", row(&kimi)).unwrap();

    let burning = window("5H", 70, Some("later"), Some(14_400));
    let sustainable = QuotaWindow {
        remaining_percent: Some(80),
        ..burning.clone()
    };
    writeln!(out, "=== short-window projection (2 window rows) ===").unwrap();
    for sample in [&burning, &sustainable] {
        let compact = report("codex-1", HarnessKind::Codex, vec![sample.clone()], None);
        writeln!(
            out,
            "{}% remaining | exhausts before reset: {} | {}",
            sample.remaining_percent.unwrap(),
            projects_exhaustion(sample, 0),
            compact.compact()
        )
        .unwrap();
    }

    mj_core::golden::assert_golden(env!("CARGO_MANIFEST_DIR"), "quota-compact-row", &out);
}

/// A managed-install `codex app-server` stand-in that logs each request line,
/// so a test can assert the exact protocol exchange.
#[cfg(unix)]
fn managed_codex_cache_root(directory: &Path) -> std::path::PathBuf {
    directory.join("managed-cache")
}

#[cfg(unix)]
fn fake_codex_app_server(
    directory: &Path,
    script: &str,
) -> (BTreeMap<String, String>, std::path::PathBuf) {
    crate::codex_usage::install_fake_managed_codex(&managed_codex_cache_root(directory), script);
    let log = directory.join("requests.jsonl");
    let environment = BTreeMap::from([
        ("PATH".to_owned(), directory.to_string_lossy().into_owned()),
        (
            "CODEX_USAGE_TEST_LOG".to_owned(),
            log.to_string_lossy().into_owned(),
        ),
        (
            "CODEX_AUTH_FILE".to_owned(),
            directory.join("auth.json").to_string_lossy().into_owned(),
        ),
    ]);
    (environment, log)
}

/// A Codex `auth.json` whose access token is a JWT expiring `expires_in`
/// from now, last refreshed `refreshed_ago` before now.
#[cfg(unix)]
fn write_codex_auth(home: &Path, expires_in: Duration, refreshed_ago: Duration) {
    use base64::Engine as _;

    let now = chrono::Utc::now();
    let expiry = (now + chrono::TimeDelta::from_std(expires_in).unwrap()).timestamp();
    let segment = |value: Value| {
        base64::engine::general_purpose::URL_SAFE_NO_PAD.encode(serde_json::to_vec(&value).unwrap())
    };
    let access_token = format!(
        "{}.{}.signature-is-never-checked",
        segment(serde_json::json!({ "alg": "RS256", "typ": "JWT" })),
        segment(serde_json::json!({ "exp": expiry })),
    );
    let body = serde_json::json!({
        "auth_mode": "chatgpt",
        "tokens": {
            "access_token": access_token,
            "refresh_token": "refresh",
            "id_token": "id",
            "account_id": "account",
        },
        "last_refresh": (now - chrono::TimeDelta::from_std(refreshed_ago).unwrap())
            .to_rfc3339(),
    });
    std::fs::write(home.join("auth.json"), serde_json::to_vec(&body).unwrap()).unwrap();
}

#[cfg(unix)]
fn codex_request_log(log: &Path) -> Vec<Value> {
    std::fs::read_to_string(log)
        .unwrap()
        .lines()
        .map(|line| serde_json::from_str::<Value>(line).unwrap())
        .collect()
}

#[cfg(unix)]
fn codex_quota_request(
    directory: &Path,
    environment: BTreeMap<String, String>,
) -> QuotaRefreshRequest {
    QuotaRefreshRequest {
        profile_id: "codex".into(),
        harness: HarnessKind::Codex,
        auth_scheme: AuthScheme::NativeLogin,
        source_home: directory.to_path_buf(),
        environment,
        cwd: directory.to_path_buf(),
        codex_source: CodexQuotaSource::ChatGptLogin,
        opencode_usage_priced: false,
    }
}

/// How many times the fake app-server has started. Each start appends a line
/// to `<request log>.starts`.
#[cfg(unix)]
fn codex_starts(log: &Path) -> usize {
    let mut path = log.as_os_str().to_owned();
    path.push(".starts");
    std::fs::read_to_string(path)
        .map(|text| text.lines().count())
        .unwrap_or(0)
}

#[cfg(unix)]
async fn poll_codex_profile(
    directory: &Path,
    environment: BTreeMap<String, String>,
) -> QuotaRefreshOutcome {
    let (outcome, client) = refresh_profile_with_cache_root(
        codex_quota_request(directory, environment),
        None,
        Some(managed_codex_cache_root(directory)),
    )
    .await;
    if let Some(client) = client {
        client.shutdown().await;
    }
    outcome
}

#[cfg(unix)]
// Hard-won: c94c68c0: host and container could spend the same Codex refresh token and kill a live turn
#[tokio::test]
async fn a_codex_login_near_expiry_is_rotated_before_the_usage_query() {
    let directory = tempfile::tempdir().unwrap();
    // Ten minutes left on a one-hour token: inside the one-hour margin.
    write_codex_auth(
        directory.path(),
        Duration::from_secs(600),
        Duration::from_secs(3_000),
    );
    let (environment, log) = fake_codex_app_server(
        directory.path(),
        r#"#!/bin/sh
read_and_log() {
IFS= read -r line || exit 1
printf '%s\n' "$line" >> "$CODEX_USAGE_TEST_LOG"
}
read_and_log
printf '%s\n' '{"id":1,"result":{}}'
read_and_log
read_and_log
printf '%s\n' '{"auth_mode":"chatgpt","tokens":{"access_token":"rotated"}}' > "$CODEX_AUTH_FILE"
printf '%s\n' '{"id":2,"result":{"account":{"type":"chatgpt"}}}'
read_and_log
printf '%s\n' '{"id":3,"result":{"account":{"type":"chatgpt"}}}'
read_and_log
printf '%s\n' '{"id":4,"result":{"rateLimitResetCredits":{"availableCount":1},"rateLimits":{"primary":{"usedPercent":25,"windowDurationMins":300},"credits":{"hasCredits":true,"unlimited":false,"balance":"12.75"}}}}'
"#,
    );

    let outcome = poll_codex_profile(directory.path(), environment).await;

    assert_eq!(outcome.report.error, None);
    assert_eq!(outcome.report.banked_resets, Some(1));
    assert_eq!(
        outcome.report.paid_credits,
        mj_client::quota::PaidCredits::limited(12.75)
    );
    assert_eq!(
        outcome.report.five_hour_window().unwrap().remaining_percent,
        Some(75)
    );
    // The rotated file has to reach live sessions, which is what the
    // changed-credentials flag asks the daemon to do.
    assert!(outcome.credentials_changed);

    let messages = codex_request_log(&log);
    assert_eq!(messages.len(), 5);
    assert_eq!(messages[0]["method"], "initialize");
    assert_eq!(messages[1]["method"], "initialized");
    assert_eq!(messages[2]["method"], "account/read");
    assert_eq!(messages[2]["params"]["refreshToken"], true);
    assert_eq!(messages[3]["method"], "account/read");
    assert_eq!(messages[3]["params"]["refreshToken"], false);
    assert_eq!(messages[4]["method"], "account/rateLimits/read");
}

#[cfg(unix)]
// Hard-won: #1485: separate daemons could concurrently spend one Codex refresh token
#[tokio::test]
async fn codex_quota_processes_share_refresh_ownership_and_recheck_expiry() {
    use tokio::io::{AsyncReadExt as _, AsyncWriteExt as _};

    const CHILD_HOME: &str = "MJ_CODEX_QUOTA_TRANSACTION_HOME";
    const CHILD_ENV: &str = "MJ_CODEX_QUOTA_TRANSACTION_ENV";
    if let Some(home) = std::env::var_os(CHILD_HOME) {
        let environment = serde_json::from_str(&std::env::var(CHILD_ENV).unwrap()).unwrap();
        let outcome = poll_codex_profile(Path::new(&home), environment).await;
        assert_eq!(outcome.report.error, None);
        return;
    }

    let directory = tempfile::tempdir().unwrap();
    let unrelated = tempfile::tempdir().unwrap();
    write_codex_auth(
        directory.path(),
        Duration::from_secs(600),
        Duration::from_secs(3_000),
    );
    write_codex_auth(
        unrelated.path(),
        Duration::from_secs(10 * 3_600),
        Duration::from_secs(3_600),
    );
    // The first app-server stops inside its refresh RPC. The socket gives the
    // parent ownership of the interleaving; no live provider is contacted.
    let socket_path = directory.path().join("refresh.sock");
    let listener = tokio::net::UnixListener::bind(&socket_path).unwrap();
    let script = r#"#!/usr/bin/python3
import json, os, socket, sys
for line in sys.stdin:
    message = json.loads(line)
    with open(os.environ['CODEX_USAGE_TEST_LOG'], 'a') as log:
        log.write(line)
    method = message.get('method')
    if method == 'initialized':
        continue
    if method == 'account/read':
        if message['params']['refreshToken']:
            with socket.socket(socket.AF_UNIX) as control:
                control.connect(os.environ['CODEX_REFRESH_SOCKET'])
                control.sendall(b'R')
                assert control.recv(1) == b'G'
            with open(os.environ['CODEX_FRESH_AUTH']) as source:
                fresh = source.read()
            with open(os.environ['CODEX_AUTH_FILE'], 'w') as target:
                target.write(fresh)
        result = {'account': {'type': 'chatgpt'}}
    elif method == 'account/rateLimits/read':
        result = {'rateLimits': {'primary': {'usedPercent': 25, 'windowDurationMins': 300}}}
    else:
        result = {}
    print(json.dumps({'id': message['id'], 'result': result}), flush=True)
"#;
    // Fake commands are read by /bin/sh, so invoke Python explicitly rather
    // than relying on the source file's shebang.
    let python_script = directory.path().join("quota-server.py");
    std::fs::write(&python_script, script).unwrap();
    let launcher = format!(
        "exec /usr/bin/python3 {} \"$@\"\n",
        mj_core::targets::posix_quote(python_script.to_str().unwrap())
    );
    let (mut environment, first_log) = fake_codex_app_server(directory.path(), &launcher);
    environment.insert(
        "CODEX_REFRESH_SOCKET".into(),
        socket_path.to_string_lossy().into_owned(),
    );
    environment.insert(
        "CODEX_FRESH_AUTH".into(),
        unrelated
            .path()
            .join("auth.json")
            .to_string_lossy()
            .into_owned(),
    );
    let child = crate::test_isolation::IsolatedTest::new(crate::test_isolation::test_name(
        module_path!(),
        "codex_quota_processes_share_refresh_ownership_and_recheck_expiry",
    ))
    .env(CHILD_HOME, directory.path())
    .env(CHILD_ENV, serde_json::to_string(&environment).unwrap())
    .isolated_store(&directory.path().join("child-instance"));
    let mut child = mj_core::runtime::spawn_blocking(move || child.output());
    let (mut control, _) = tokio::select! {
        result = tokio::time::timeout(Duration::from_secs(20), listener.accept()) => {
            result.expect("first process entered its refresh").unwrap()
        }
        result = &mut child => {
            let output = result.unwrap();
            panic!(
                "first quota process exited before its refresh: {}\n{}",
                String::from_utf8_lossy(&output.stdout),
                String::from_utf8_lossy(&output.stderr)
            );
        }
    };
    assert_eq!(control.read_u8().await.unwrap(), b'R');

    let second_log = directory.path().join("second.jsonl");
    environment.insert(
        "CODEX_USAGE_TEST_LOG".into(),
        second_log.to_string_lossy().into_owned(),
    );
    let second = poll_codex_profile(directory.path(), environment);
    tokio::pin!(second);
    // Poll the contender while the first process is paused before writing.
    // Keep the future alive: a cancelled probe would not prove the reread.
    assert!(
        tokio::time::timeout(Duration::from_millis(250), &mut second)
            .await
            .is_err()
    );
    assert!(!second_log.exists(), "waiting must precede app-server RPCs");

    let (unrelated_environment, _) = fake_codex_app_server(unrelated.path(), &launcher);
    let independent = tokio::time::timeout(
        Duration::from_secs(20),
        poll_codex_profile(unrelated.path(), unrelated_environment),
    )
    .await
    .expect("a different credential home must not wait");
    assert_eq!(independent.report.error, None);

    control.write_all(b"G").await.unwrap();
    let second = tokio::time::timeout(Duration::from_secs(20), &mut second)
        .await
        .expect("the waiting probe resumes after the first transaction");
    assert_eq!(second.report.error, None);
    let child = child.await.unwrap();
    assert!(
        child.status.success(),
        "first quota process failed: {}\n{}",
        String::from_utf8_lossy(&child.stdout),
        String::from_utf8_lossy(&child.stderr)
    );
    let rotations = |log: &Path| {
        codex_request_log(log)
            .iter()
            .filter(|message| message["params"]["refreshToken"] == true)
            .count()
    };
    assert_eq!(rotations(&first_log), 1);
    assert_eq!(
        rotations(&second_log),
        0,
        "expiry must be reread after waiting"
    );
}

#[cfg(unix)]
#[tokio::test]
async fn a_codex_login_far_from_expiry_is_polled_without_a_rotation() {
    let directory = tempfile::tempdir().unwrap();
    // Ten hours left on an eleven-hour token: outside both margins.
    write_codex_auth(
        directory.path(),
        Duration::from_secs(10 * 3_600),
        Duration::from_secs(3_600),
    );
    let (environment, log) = fake_codex_app_server(
        directory.path(),
        r#"#!/bin/sh
read_and_log() {
IFS= read -r line || exit 1
printf '%s\n' "$line" >> "$CODEX_USAGE_TEST_LOG"
}
read_and_log
printf '%s\n' '{"id":1,"result":{}}'
read_and_log
read_and_log
printf '%s\n' '{"id":2,"result":{"account":{"type":"chatgpt"}}}'
read_and_log
printf '%s\n' '{"id":3,"result":{"rateLimits":{"planType":"pro","primary":{"usedPercent":25,"windowDurationMins":300}}}}'
"#,
    );

    let outcome = poll_codex_profile(directory.path(), environment).await;

    assert_eq!(outcome.report.error, None);
    assert_eq!(outcome.report.monthly_price_usd, Some(200));
    let [window] = outcome.report.windows.as_slice() else {
        panic!("expected one quota window")
    };
    assert_eq!((window.used, window.limit), (None, None));
    assert!(!outcome.credentials_changed);

    let messages = codex_request_log(&log);
    assert_eq!(messages.len(), 4);
    assert_eq!(messages[0]["method"], "initialize");
    assert_eq!(messages[1]["method"], "initialized");
    assert_eq!(messages[2]["params"]["refreshToken"], false);
    assert_eq!(messages[3]["method"], "account/rateLimits/read");
}

#[cfg(unix)]
#[tokio::test]
async fn a_codex_app_server_without_the_refresh_flag_still_reports_quota() {
    let directory = tempfile::tempdir().unwrap();
    write_codex_auth(
        directory.path(),
        Duration::from_secs(600),
        Duration::from_secs(3_000),
    );
    let (environment, _log) = fake_codex_app_server(
        directory.path(),
        r#"#!/bin/sh
IFS= read -r line || exit 1
printf '%s\n' '{"id":1,"result":{}}'
IFS= read -r line || exit 1
IFS= read -r line || exit 1
printf '%s\n' '{"id":2,"error":{"code":-32601,"message":"unknown parameter"}}'
IFS= read -r line || exit 1
printf '%s\n' '{"id":3,"result":{"account":{"type":"chatgpt"}}}'
IFS= read -r line || exit 1
printf '%s\n' '{"id":4,"result":{"rateLimits":{"primary":{"usedPercent":40,"windowDurationMins":300}}}}'
"#,
    );

    let outcome = poll_codex_profile(directory.path(), environment).await;

    assert_eq!(outcome.report.error, None);
    assert_eq!(
        outcome.report.five_hour_window().unwrap().remaining_percent,
        Some(60)
    );
}

#[cfg(unix)]
// Hard-won: 7f4649508: re-preparing Codex rejected a healthy cached client after its CLI disappeared.
#[tokio::test]
async fn cached_codex_keeps_polling_after_its_launcher_disappears() {
    let directory = tempfile::tempdir().unwrap();
    write_codex_auth(
        directory.path(),
        Duration::from_secs(36_000),
        Duration::from_secs(3_600),
    );
    let script = r#"#!/bin/sh
id=0
while IFS= read -r line; do
    case "$line" in
        *'"method":"initialized"'*) continue ;;
    esac
    id=$((id + 1))
    case "$line" in
        *'"method":"account/read"'*) result='{"account":{"type":"chatgpt"}}' ;;
        *'"method":"account/rateLimits/read"'*) result='{"rateLimits":{"primary":{"usedPercent":25,"windowDurationMins":300}}}' ;;
        *) result='{}' ;;
    esac
    printf '{"id":%s,"result":%s}\n' "$id" "$result"
done
"#;
    mj_core::test_hooks::install_fake_command(directory.path(), "codex", script);
    let request = codex_quota_request(
        directory.path(),
        BTreeMap::from([
            (
                "PATH".into(),
                directory.path().to_string_lossy().into_owned(),
            ),
            // If lookup is retried after the executable disappears, preparation
            // fails deterministically without touching the host cache or network.
            ("XDG_CACHE_HOME".into(), "relative-cache-is-unusable".into()),
        ]),
    );
    let (first, client) = refresh_profile_with_cache_root(request.clone(), None, None).await;
    assert_eq!(first.report.error, None);
    assert!(client.is_some());
    std::fs::remove_file(directory.path().join("codex")).unwrap();
    let (second, client) = refresh_profile_with_cache_root(request.clone(), client, None).await;
    // Stop the child even if the assertion below detects the regression.
    client.expect("cached app-server survives").shutdown().await;
    assert_eq!(second.report.error, None);
    assert_eq!(
        second.report.five_hour_window().unwrap().remaining_percent,
        Some(75)
    );
    // Hard-won: ce1937477: a fresh installation failure lost its actionable cause in the quota report.
    let (unavailable, client) = refresh_profile_with_cache_root(request, None, None).await;
    assert!(client.is_none());
    let error = unavailable
        .report
        .error
        .expect("the stopped client cannot serve this poll");
    assert!(
        error.contains("could not prepare the pinned harness"),
        "{error}"
    );
    assert!(
        error.contains("managed harness cache root must be absolute"),
        "{error}"
    );
}

// macOS filesystems reject the non-UTF-8 directory name this fixture needs.
#[cfg(all(unix, not(target_os = "macos")))]
// Hard-won: 7f4649508: an ambient CLI's non-UTF-8 directory was replaced before process startup.
#[tokio::test]
async fn inherited_native_path_reports_a_non_utf8_quota_harness() {
    use std::os::unix::ffi::OsStringExt as _;
    const CHILD_HOME: &str = "MJ_NATIVE_QUOTA_PATH_HOME";
    if let Some(home) = std::env::var_os(CHILD_HOME) {
        let request = codex_quota_request(
            Path::new(&home),
            BTreeMap::from([("XDG_CACHE_HOME".into(), "relative-cache-is-unusable".into())]),
        );
        let (outcome, client) = refresh_profile_with_cache_root(request, None, None).await;
        assert!(client.is_none());
        let error = outcome
            .report
            .error
            .expect("native path cannot enter CommandSpec");
        assert!(
            error.contains("quota harness path is not UTF-8:"),
            "{error}"
        );
        assert!(error.contains("bin-"), "{error}");
        return;
    }
    let directory = tempfile::tempdir().unwrap();
    write_codex_auth(
        directory.path(),
        Duration::from_secs(36_000),
        Duration::from_secs(3_600),
    );
    let bin = directory
        .path()
        .join(std::ffi::OsString::from_vec(b"bin-\xff".to_vec()));
    std::fs::create_dir(&bin).unwrap();
    mj_core::test_hooks::install_fake_command(
        &bin,
        "codex",
        r#"#!/bin/sh
IFS= read -r line || exit 1
printf '%s\n' '{"id":1,"result":{}}'
IFS= read -r line || exit 1
IFS= read -r line || exit 1
printf '%s\n' '{"id":2,"result":{"account":{"type":"chatgpt"}}}'
IFS= read -r line || exit 1
printf '%s\n' '{"id":3,"result":{"rateLimits":{"primary":{"usedPercent":25,"windowDurationMins":300}}}}'
IFS= read -r line
"#,
    );
    let child = crate::test_isolation::IsolatedTest::new(crate::test_isolation::test_name(
        module_path!(),
        "inherited_native_path_reports_a_non_utf8_quota_harness",
    ))
    .env(CHILD_HOME, directory.path())
    .env("PATH", std::env::join_paths([bin]).unwrap())
    .isolated_store(&directory.path().join("child-instance"));
    let output = mj_core::runtime::spawn_blocking(move || child.output())
        .await
        .unwrap();
    assert!(
        output.status.success(),
        "{}\n{}",
        String::from_utf8_lossy(&output.stdout),
        String::from_utf8_lossy(&output.stderr)
    );
}

/// A profile switched off the ChatGPT login stops the app-server cached for it
/// instead of handing it back to be kept until the daemon exits.
#[cfg(unix)]
#[tokio::test]
async fn a_cached_app_server_stops_when_the_profile_leaves_the_chatgpt_login() {
    let directory = tempfile::tempdir().unwrap();
    write_codex_auth(
        directory.path(),
        Duration::from_secs(10 * 3_600),
        Duration::from_secs(3_600),
    );
    let (environment, _log) = fake_codex_app_server(
        directory.path(),
        r#"#!/bin/sh
IFS= read -r line || exit 1
printf '%s\n' '{"id":1,"result":{}}'
IFS= read -r line || exit 1
IFS= read -r line || exit 1
printf '%s\n' '{"id":2,"result":{"account":{"type":"chatgpt"}}}'
IFS= read -r line || exit 1
printf '%s\n' '{"id":3,"result":{"rateLimits":{"primary":{"usedPercent":9,"windowDurationMins":300}}}}'
IFS= read -r line
"#,
    );
    let request = codex_quota_request(directory.path(), environment);
    let (first, client) = refresh_profile_with_cache_root(
        request.clone(),
        None,
        Some(managed_codex_cache_root(directory.path())),
    )
    .await;
    assert_eq!(first.report.error, None);
    assert!(client.is_some(), "the ChatGPT poll caches its app-server");

    let switched = QuotaRefreshRequest {
        codex_source: CodexQuotaSource::UsagePriced {
            provider: "ollama".into(),
        },
        ..request
    };
    let (second, client) = refresh_profile_with_cache_root(
        switched,
        client,
        Some(managed_codex_cache_root(directory.path())),
    )
    .await;
    assert!(second.report.is_usage_priced());
    assert!(client.is_none(), "the unused app-server is stopped");
}

/// A rotation that fails in an app-server this poll started ends the poll:
/// starting another one for the quota read would repeat the failure (#1224).
#[cfg(unix)]
#[tokio::test]
async fn a_failed_rotation_in_a_new_app_server_ends_the_poll() {
    let directory = tempfile::tempdir().unwrap();
    write_codex_auth(
        directory.path(),
        Duration::from_secs(600),
        Duration::from_secs(3_000),
    );
    let (environment, log) = fake_codex_app_server(
        directory.path(),
        r#"#!/bin/sh
printf 'start\n' >> "$CODEX_USAGE_TEST_LOG.starts"
read_and_log() {
IFS= read -r line || exit 1
printf '%s\n' "$line" >> "$CODEX_USAGE_TEST_LOG"
}
read_and_log
printf '%s\n' '{"id":1,"result":{}}'
read_and_log
read_and_log
printf '%s\n' '{"id":2,"result":{"account":null}}'
IFS= read -r line
"#,
    );

    let outcome = poll_codex_profile(directory.path(), environment).await;

    assert_eq!(
        outcome.report.error.as_deref(),
        Some("not signed in with ChatGPT")
    );
    assert_eq!(codex_starts(&log), 1);
    let messages = codex_request_log(&log);
    assert_eq!(messages.len(), 3);
    assert_eq!(messages[2]["params"]["refreshToken"], true);
}

/// The #1224 case: a cached app-server whose rotation fails stays signed out
/// until it restarts. The poll replaces it and reads the quota with the new
/// one, which reads the credential file again.
#[cfg(unix)]
// Hard-won: 4de4844fb: cached rotation recovery reused a disappeared CLI instead of preparing its replacement.
#[tokio::test]
async fn a_failed_rotation_in_a_cached_app_server_recovers_in_the_same_poll() {
    let directory = tempfile::tempdir().unwrap();
    write_codex_auth(
        directory.path(),
        Duration::from_secs(10 * 3_600),
        Duration::from_secs(3_600),
    );
    let script = r#"#!/bin/sh
starts="$CODEX_USAGE_TEST_LOG.starts"
started_before=no
[ -e "$starts" ] && started_before=yes
printf 'start\n' >> "$starts"
IFS= read -r line || exit 1
printf '%s\n' '{"id":1,"result":{}}'
IFS= read -r line || exit 1
IFS= read -r line || exit 1
printf '%s\n' '{"id":2,"result":{"account":{"type":"chatgpt"}}}'
IFS= read -r line || exit 1
if [ "$started_before" = no ]; then
    printf '%s\n' '{"id":3,"result":{"rateLimits":{"primary":{"usedPercent":10,"windowDurationMins":300}}}}'
    IFS= read -r line || exit 1
    printf '%s\n' '{"id":4,"result":{"account":null}}'
else
    printf '%s\n' '{"id":3,"result":{"rateLimits":{"primary":{"usedPercent":29,"windowDurationMins":10080}}}}'
fi
IFS= read -r line
"#;
    let (mut environment, log) = fake_codex_app_server(directory.path(), script);
    let replacement_bin = directory.path().join("replacement-bin");
    std::fs::create_dir(&replacement_bin).unwrap();
    mj_core::test_hooks::install_fake_command(directory.path(), "codex", script);
    environment.insert(
        "PATH".into(),
        std::env::join_paths([directory.path(), &replacement_bin])
            .unwrap()
            .into_string()
            .unwrap(),
    );
    environment.insert("XDG_CACHE_HOME".into(), "relative-cache-is-unusable".into());

    let (first, client) = refresh_profile_with_cache_root(
        codex_quota_request(directory.path(), environment.clone()),
        None,
        None,
    )
    .await;
    assert_eq!(first.report.error, None);
    assert!(client.is_some(), "the first poll caches its app-server");

    std::fs::remove_file(directory.path().join("codex")).unwrap();
    mj_core::test_hooks::install_fake_command(&replacement_bin, "codex", script);
    write_codex_auth(
        directory.path(),
        Duration::from_secs(600),
        Duration::from_secs(3_000),
    );
    let (second, client) = refresh_profile_with_cache_root(
        codex_quota_request(directory.path(), environment),
        client,
        None,
    )
    .await;
    if let Some(client) = client {
        client.shutdown().await;
    }

    assert_eq!(second.report.error, None);
    assert_eq!(
        second.report.weekly_window().unwrap().remaining_percent,
        Some(71)
    );
    assert_eq!(codex_starts(&log), 2);
}

#[test]
fn a_codex_refresh_margin_is_an_hour_or_a_tenth_of_the_token_life() {
    let hour = 3_600_000;
    let now = 1_800_000_000_000;
    // A short-lived token: the flat hour decides.
    assert!(codex_login_needs_refresh(
        Some(now + hour / 2),
        Some(now - hour / 2),
        now
    ));
    assert!(!codex_login_needs_refresh(
        Some(now + 2 * hour),
        Some(now - hour),
        now
    ));
    // A long-lived token: a tenth of its life is wider than the hour.
    assert!(codex_login_needs_refresh(
        Some(now + 3 * hour),
        Some(now - 40 * hour),
        now
    ));
    // Without a last refresh, only the flat hour is known.
    assert!(codex_login_needs_refresh(Some(now + hour / 2), None, now));
    assert!(!codex_login_needs_refresh(Some(now + 3 * hour), None, now));
    // An unreadable expiry is not a reason to spend the refresh token.
    assert!(!codex_login_needs_refresh(None, Some(now - hour), now));
}

#[cfg(unix)]
#[tokio::test]
async fn an_unreachable_grok_reports_the_failure_instead_of_a_zero_reading() {
    let directory = tempfile::tempdir().unwrap();

    mj_core::test_hooks::install_fake_command(directory.path(), "grok", "#!/bin/sh\nexit 1\n");

    let (outcome, _) = refresh_profile_with_cache_root(
        QuotaRefreshRequest {
            profile_id: "grok".into(),
            harness: HarnessKind::Grok,
            auth_scheme: AuthScheme::NativeLogin,
            source_home: directory.path().to_path_buf(),
            environment: BTreeMap::from([(
                "PATH".to_owned(),
                directory.path().to_string_lossy().into_owned(),
            )]),
            cwd: directory.path().to_path_buf(),
            codex_source: CodexQuotaSource::ChatGptLogin,
            opencode_usage_priced: false,
        },
        None,
        None,
    )
    .await;
    let report = outcome.report;

    assert!(report.windows.is_empty());
    assert_eq!(
        report.error.as_deref(),
        Some("grok agent stdio exited before answering the usage request")
    );
}

#[tokio::test]
async fn muse_quota_refresh_recovers_and_populates_dashboard_windows() {
    let directory = tempfile::tempdir().unwrap();
    let credentials = br#"{"providers":{"meta":{"access_token":"profile-token"}}}"#;
    std::fs::write(directory.path().join("auth.json"), credentials).unwrap();
    let rejected = Arc::new(std::sync::atomic::AtomicBool::new(true));
    let app = Router::new()
        .route(
            "/muse-code/key",
            post(
                |State(rejected): State<Arc<std::sync::atomic::AtomicBool>>,
                 headers: HeaderMap,
                 Json(body): Json<Value>| async move {
                    assert_eq!(headers["authorization"], "Bearer profile-token");
                    assert_eq!(body, serde_json::json!({"onboard": false}));
                    if rejected.load(std::sync::atomic::Ordering::SeqCst) {
                        return (StatusCode::UNAUTHORIZED, Json(serde_json::json!({})));
                    }
                    (
                        StatusCode::OK,
                        Json(serde_json::json!({
                            "api_key": "must-not-be-persisted",
                            "subs_usage": {
                                "weekly": {"used_percent": 1, "resets_at": 1789344000},
                                "window": {
                                    "used_percent": 3,
                                    "window_duration_mins": 300,
                                    "resets_at": 1788890595
                                }
                            }
                        })),
                    )
                },
            ),
        )
        .with_state(rejected.clone());
    let listener = tokio::net::TcpListener::bind("127.0.0.1:0").await.unwrap();
    let address = listener.local_addr().unwrap();
    let server = mj_core::runtime::spawn(async move { axum::serve(listener, app).await.unwrap() });
    let request = QuotaRefreshRequest {
        profile_id: "muse".into(),
        harness: HarnessKind::Muse,
        auth_scheme: AuthScheme::NativeLogin,
        source_home: directory.path().to_path_buf(),
        environment: BTreeMap::from([("TBH_MINT_BASE_URL".into(), format!("http://{address}"))]),
        cwd: directory.path().to_path_buf(),
        codex_source: CodexQuotaSource::ChatGptLogin,
        opencode_usage_priced: false,
    };
    let mut manager = QuotaManager::default();
    manager
        .refresh_profiles(vec![request.clone()], |_| async {})
        .await;
    assert!(manager.reports()["muse"].error.is_some());
    rejected.store(false, std::sync::atomic::Ordering::SeqCst);
    manager
        .refresh_profiles(vec![request], |outcome| async move {
            assert!(!outcome.credentials_changed);
        })
        .await;
    let report = &manager.reports()["muse"];
    assert_eq!(report.error, None);
    assert_eq!(report.extra, None);
    assert_eq!(report.weekly_window().unwrap().remaining_percent, Some(99));
    assert_eq!(
        report.five_hour_window().unwrap().remaining_percent,
        Some(97)
    );
    assert_eq!(
        report.weekly_window().unwrap().resets_at_epoch_seconds,
        Some(1789344000)
    );
    assert!(report.weekly_window().unwrap().resets.is_some());
    assert!(report.compact().contains("Week 99% left"));
    assert_eq!(
        std::fs::read(directory.path().join("auth.json")).unwrap(),
        credentials
    );
    manager.shutdown().await;
    server.abort();
    assert!(server.await.unwrap_err().is_cancelled());
}

/// While no five-hour window is open, Meta's key endpoint answers without any
/// usage, weekly included. The weekly figure is carried across that from the
/// probes the daemon saved, but only while they leave no gap a window could
/// open and close in unseen.
///
/// Runs alone in a child process: the database writer is process-wide.
#[test]
fn an_idle_muse_profile_keeps_its_weekly_figure_only_across_continuous_probes() {
    const TEST: &str = "an_idle_muse_profile_keeps_its_weekly_figure_only_across_continuous_probes";
    const CHILD: &str = "MJ_MUSE_IDLE_QUOTA_TEST_CHILD";
    if std::env::var_os(CHILD).is_none() {
        let root = tempfile::tempdir().unwrap();
        crate::test_isolation::IsolatedTest::new(crate::test_isolation::test_name(
            module_path!(),
            TEST,
        ))
        .env(CHILD, "1")
        .isolated_store(root.path())
        .run();
        return;
    }
    tokio::runtime::Builder::new_current_thread()
        .enable_all()
        .build()
        .unwrap()
        .block_on(idle_muse_quota_carries_the_week_across_continuous_probes());
}

async fn idle_muse_quota_carries_the_week_across_continuous_probes() {
    let _writer = crate::database::install_isolated_test_writer();
    let home = tempfile::tempdir().unwrap();
    std::fs::write(
        home.path().join("auth.json"),
        br#"{"providers":{"meta":{"access_token":"profile-token"}}}"#,
    )
    .unwrap();
    let mints = Arc::new(std::sync::atomic::AtomicUsize::new(0));
    // Meta's answer while idle, as recorded live on 2026-11-19 with the
    // account details replaced: no `subs_usage` key at all.
    let app = Router::new()
        .route(
            "/muse-code/key",
            post(
                |State(mints): State<Arc<std::sync::atomic::AtomicUsize>>| async move {
                    mints.fetch_add(1, std::sync::atomic::Ordering::SeqCst);
                    Json(serde_json::json!({
                        "action_url": null,
                        "api_key": "must-not-be-persisted",
                        "base_url": "https://api.meta.ai/v1",
                        "can_subscribe": false,
                        "has_payment_method": false,
                        "is_subs_active": true,
                        "is_subs_upgrade_available": false,
                        "payment_method": null,
                        "require_payment": false,
                        "show_subs_upsell": true,
                        "subs_tier_id": "1",
                        "subs_tier_name": "Muse Code Everyday Usage",
                        "user_avatar_url": null,
                        "user_email": "user@example.com",
                        "user_full_name": "Example User"
                    }))
                },
            ),
        )
        .with_state(mints.clone());
    let listener = tokio::net::TcpListener::bind("127.0.0.1:0").await.unwrap();
    let address = listener.local_addr().unwrap();
    let server = mj_core::runtime::spawn(async move { axum::serve(listener, app).await.unwrap() });
    // Profiles sharing one home share Meta's one answer, and each keeps its
    // own probe history.
    let request = |profile_id: &str| QuotaRefreshRequest {
        profile_id: profile_id.into(),
        harness: HarnessKind::Muse,
        auth_scheme: AuthScheme::NativeLogin,
        source_home: home.path().to_path_buf(),
        environment: BTreeMap::from([("TBH_MINT_BASE_URL".into(), format!("http://{address}"))]),
        cwd: home.path().to_path_buf(),
        codex_source: CodexQuotaSource::ChatGptLogin,
        opencode_usage_priced: false,
    };
    let now = mj_core::clock::epoch_seconds();
    let window = |label: &str, remaining: u8, reset: Option<i64>| QuotaWindow {
        label: label.into(),
        remaining_percent: Some(remaining),
        duration_seconds: Some(if label == "Week" { 604_800 } else { 18_000 }),
        model_scope: None,
        used: None,
        limit: None,
        resets: reset.and_then(format_reset_local_seconds),
        resets_at_epoch_seconds: reset,
    };
    let saved = |profile_id: &str, ago: u64, windows: Vec<QuotaWindow>, extra: Option<&str>| {
        let report = ProfileQuota {
            account_identity_hash: None,

            paid_credits: None,
            monthly_price_usd: None,
            banked_resets: None,
            profile_id: profile_id.into(),
            harness: HarnessKind::Muse,
            windows,
            extra: extra.map(str::to_owned),
            error: None,
            refreshed_at_epoch_seconds: now - ago,
            rate_limited_until_epoch_seconds: None,
            next_check_at_epoch_seconds: None,
        };
        let identity = request(profile_id).cache_identity();
        async move {
            mj_core::runtime::spawn_blocking(move || {
                crate::database::save_quota_report(&identity, &report)
            })
            .await
            .unwrap()
            .unwrap();
        }
    };
    let probe = |profile_id: &str| {
        let request = request(profile_id);
        async move {
            refresh_profile_with_cache_root(request, None, None)
                .await
                .0
                .report
        }
    };
    let week_reset = now as i64 + 3 * 86_400;
    let week = window("Week", 78, Some(week_reset));

    // An hour after a reading with a window open: the week holds, and the
    // five-hour window is idle, so it is left out.
    saved(
        "muse",
        3_600,
        vec![week.clone(), window("5H", 94, Some(now as i64 - 600))],
        None,
    )
    .await;
    let report = probe("muse").await;
    assert_eq!(report.error, None);
    assert_eq!(report.windows, std::slice::from_ref(&week));
    assert_eq!(report.extra, None);
    assert!(report.compact().starts_with("Week 78% left"));
    // The idle probe is itself saved, so the next one carries from it.
    assert_eq!(probe("muse").await.windows, std::slice::from_ref(&week));

    // Probes served during a rate limit observed nothing, and the last one
    // that did is too old: a window could have come and gone since.
    saved("muse-held", 6 * 3_600, vec![week.clone()], None).await;
    saved("muse-held", 3_600, vec![week.clone()], Some("rate limited")).await;
    let report = probe("muse-held").await;
    assert_eq!(report.error, None);
    assert!(report.windows.is_empty());
    assert_eq!(report.windowless_label(), Some(IDLE_LABEL));
    assert_eq!(report.compact(), "idle");

    // Just past the five-hour window less the gate's cache age.
    saved("muse-gap", 4 * 3_600 + 55 * 60, vec![week.clone()], None).await;
    assert_eq!(probe("muse-gap").await.windowless_label(), Some(IDLE_LABEL));

    // The week reset while nothing ran: it is full, next reset unknown.
    saved(
        "muse-reset",
        1_800,
        vec![window("Week", 60, Some(now as i64 - 600))],
        None,
    )
    .await;
    assert_eq!(
        probe("muse-reset").await.windows,
        [window("Week", 100, None)]
    );

    // Every profile was answered from Meta's one idle reply.
    assert_eq!(mints.load(std::sync::atomic::Ordering::SeqCst), 1);
    server.abort();
}

/// Launch finding R12-2 (also R11): the Profiles pane showed the claude
/// quota as "unavailable" for about eight minutes, and neither the daemon's
/// nor the dashboard's log said why. A failed probe was stored as the
/// report's error and logged nowhere; the pane shows only a short label for
/// it. The reason is logged at info when a profile's quota stops being
/// readable, once while it keeps failing the same way, and again when it can
/// be read.
///
/// Other quota tests reach the same log lines on their own threads, and
/// tracing decides once per process whether a line is wanted, so this runs
/// alone in a child process with a global subscriber.
// Hard-won: e9fa6be0: quota failures appeared as unavailable without a diagnostic reason
#[test]
fn a_profile_whose_quota_cannot_be_read_says_why_in_the_log_once() {
    const TEST: &str = "a_profile_whose_quota_cannot_be_read_says_why_in_the_log_once";
    const CHILD: &str = "MJ_QUOTA_LOG_TEST_CHILD";
    if std::env::var_os(CHILD).is_none() {
        let root = tempfile::tempdir().unwrap();
        crate::test_isolation::IsolatedTest::new(crate::test_isolation::test_name(
            module_path!(),
            TEST,
        ))
        .env(CHILD, "1")
        .isolated_store(root.path())
        .run();
        return;
    }
    let log = crate::test_log::CapturedLog::default();
    tracing::subscriber::set_global_default(log.clone()).expect("the only global subscriber");
    tokio::runtime::Builder::new_current_thread()
        .enable_all()
        .build()
        .unwrap()
        .block_on(quota_failure_and_recovery_are_logged_once(log));
}

async fn quota_failure_and_recovery_are_logged_once(log: crate::test_log::CapturedLog) {
    let _writer = crate::database::install_isolated_test_writer();
    let directory = tempfile::tempdir().unwrap();
    std::fs::write(
        directory.path().join("auth.json"),
        br#"{"providers":{"meta":{"access_token":"profile-token"}}}"#,
    )
    .unwrap();
    let status = Arc::new(Mutex::new(StatusCode::INTERNAL_SERVER_ERROR));
    let app = Router::new()
        .route(
            "/muse-code/key",
            post(|State(status): State<Arc<Mutex<StatusCode>>>| async move {
                let status = *status.lock().unwrap();
                let body = if status == StatusCode::OK {
                    serde_json::json!({"subs_usage": {"weekly": {"used_percent": 1}}})
                } else {
                    serde_json::json!({})
                };
                (status, Json(body))
            }),
        )
        .with_state(status.clone());
    let listener = tokio::net::TcpListener::bind("127.0.0.1:0").await.unwrap();
    let address = listener.local_addr().unwrap();
    let server = mj_core::runtime::spawn(async move { axum::serve(listener, app).await.unwrap() });
    let request = QuotaRefreshRequest {
        profile_id: "muse".into(),
        harness: HarnessKind::Muse,
        auth_scheme: AuthScheme::NativeLogin,
        source_home: directory.path().to_path_buf(),
        environment: BTreeMap::from([("TBH_MINT_BASE_URL".into(), format!("http://{address}"))]),
        cwd: directory.path().to_path_buf(),
        codex_source: CodexQuotaSource::ChatGptLogin,
        opencode_usage_priced: false,
    };
    // Lines logged at exactly info that contain `text`.
    let said = |text: &str| {
        log.events()
            .into_iter()
            .filter(|(level, line)| *level == tracing::Level::INFO && line.contains(text))
            .map(|(_, line)| line)
            .collect::<Vec<_>>()
    };
    let mut manager = QuotaManager::default();

    manager
        .refresh_profiles(vec![request.clone()], |_| async {})
        .await;
    let error = manager.reports()["muse"]
        .error
        .clone()
        .expect("a failed probe");
    let unreadable = said("could not read the profile's quota");
    assert_eq!(
        unreadable.len(),
        1,
        "{:#?}",
        log.at_or_above(tracing::Level::INFO)
    );
    assert!(
        unreadable[0].contains("profile_id=muse")
            && unreadable[0].contains(&format!("error={error:?}"))
            && unreadable[0].contains("shown_as=\"unavailable\""),
        "{unreadable:#?}"
    );

    // Failing the same way again is not news.
    manager
        .refresh_profiles(vec![request.clone()], |_| async {})
        .await;
    assert_eq!(said("could not read the profile's quota").len(), 1);

    // Readable again, which is said once too.
    *status.lock().unwrap() = StatusCode::OK;
    manager
        .refresh_profiles(vec![request.clone()], |_| async {})
        .await;
    assert_eq!(manager.reports()["muse"].error, None);
    manager.refresh_profiles(vec![request], |_| async {}).await;
    let readable = said("can be read again");
    assert_eq!(
        readable.len(),
        1,
        "{:#?}",
        log.at_or_above(tracing::Level::INFO)
    );
    assert!(readable[0].contains("profile_id=muse"), "{readable:#?}");
    assert_eq!(said("could not read the profile's quota").len(), 1);

    // Probe outcomes cross the HTTP reader and real writer lane. Repeated
    // failures and unchanged readings are retained, rather than deduplicated.
    let connection = rusqlite::Connection::open_with_flags(
        crate::database::database_path(),
        rusqlite::OpenFlags::SQLITE_OPEN_READ_ONLY,
    )
    .unwrap();
    let reports = connection
        .prepare("SELECT body FROM quota_history WHERE profile_id='muse' ORDER BY id")
        .unwrap()
        .query_map([], |row| row.get::<_, String>(0))
        .unwrap()
        .map(|body| serde_json::from_str::<ProfileQuota>(&body.unwrap()).unwrap())
        .collect::<Vec<_>>();
    assert_eq!(reports.len(), 4);
    for report in &reports[..2] {
        assert_eq!(report.error.as_deref(), Some(error.as_str()));
        assert!(report.windows.is_empty());
    }
    for report in &reports[2..] {
        assert!(report.error.is_none());
        assert_eq!(report.windows[0].remaining_percent, Some(99));
    }
    assert_eq!(reports[2].windows, reports[3].windows);

    manager.shutdown().await;
    server.abort();
}

#[test]
fn retry_after_is_seconds_or_an_http_date_and_the_hold_is_bounded() {
    let now = chrono::Utc
        .with_ymd_and_hms(2015, 10, 21, 7, 26, 0)
        .unwrap();
    assert_eq!(
        parse_retry_after("120", now),
        Some(Duration::from_secs(120))
    );
    assert_eq!(
        parse_retry_after("Wed, 21 Oct 2015 07:28:00 GMT", now),
        Some(Duration::from_secs(120))
    );
    assert_eq!(
        parse_retry_after("Wed, 21 Oct 2015 07:20:00 GMT", now),
        None
    );
    assert_eq!(parse_retry_after("soon", now), None);

    assert_eq!(rate_limit_hold(None), DEFAULT_RATE_LIMIT_HOLD);
    assert_eq!(DEFAULT_RATE_LIMIT_HOLD, Duration::from_secs(15 * 60));
    assert_eq!(
        rate_limit_hold(Some(Duration::from_secs(0))),
        Duration::from_secs(60)
    );
    assert_eq!(
        rate_limit_hold(Some(Duration::from_secs(300))),
        Duration::from_secs(300)
    );
    assert_eq!(
        rate_limit_hold(Some(Duration::from_secs(86_400))),
        Duration::from_secs(6 * 3600)
    );
}

fn quota_report(refreshed_at: u64, remaining: Option<u8>) -> ProfileQuota {
    ProfileQuota {
        account_identity_hash: None,

        paid_credits: None,
        monthly_price_usd: None,
        banked_resets: None,
        profile_id: "claude".into(),
        harness: HarnessKind::Claude,
        windows: remaining
            .map(|remaining| QuotaWindow {
                label: "Week".into(),
                remaining_percent: Some(remaining),
                duration_seconds: None,
                model_scope: None,
                used: None,
                limit: None,
                resets: None,
                resets_at_epoch_seconds: None,
            })
            .into_iter()
            .collect(),
        extra: None,
        error: remaining.is_none().then(|| "unavailable".to_owned()),
        refreshed_at_epoch_seconds: refreshed_at,
        rate_limited_until_epoch_seconds: None,
        next_check_at_epoch_seconds: None,
    }
}

#[test]
fn a_rate_limit_keeps_the_last_good_report_and_its_age() {
    let mut limited = quota_report(500, None);
    limited.error = Some("rate limited".into());
    limited.rate_limited_until_epoch_seconds = Some(1400);

    // Nothing good to keep: the rate-limit report itself is published.
    assert_eq!(hold_report(None, limited.clone()), limited);
    assert_eq!(
        hold_report(Some(&quota_report(400, None)), limited.clone()),
        limited
    );

    let good = quota_report(100, Some(42));
    let held = hold_report(Some(&good), limited);
    assert_eq!(held.windows, good.windows);
    assert_eq!(
        held.refreshed_at_epoch_seconds, 100,
        "the age is the good reading's"
    );
    assert_eq!(held.error, None);
    assert_eq!(held.rate_limited_until_epoch_seconds, Some(1400));
}

/// macOS reads the quota from Claude Code itself and never opens the
/// credentials file, so the expiry this asserts is not a state it can reach.
/// Running it there would also spawn the real `claude` binary.
#[cfg(not(target_os = "macos"))]
#[tokio::test]
async fn expired_claude_credentials_report_login_expired() {
    let directory = tempfile::tempdir().unwrap();
    std::fs::write(
        directory.path().join(".credentials.json"),
        serde_json::to_vec(&serde_json::json!({
            "claudeAiOauth": {
                "accessToken": "sk-ant-oat01-expired",
                "expiresAt": 1,
            }
        }))
        .unwrap(),
    )
    .unwrap();

    let (outcome, _) = refresh_profile_with_cache_root(
        QuotaRefreshRequest {
            profile_id: "claude2".into(),
            harness: HarnessKind::Claude,
            auth_scheme: AuthScheme::NativeLogin,
            source_home: directory.path().to_path_buf(),
            environment: BTreeMap::new(),
            cwd: directory.path().to_path_buf(),
            codex_source: CodexQuotaSource::ChatGptLogin,
            opencode_usage_priced: false,
        },
        None,
        None,
    )
    .await;
    let report = outcome.report;

    assert!(report.windows.is_empty());
    assert_eq!(report.error.as_deref(), Some(claude_usage::LOGIN_EXPIRED));
    assert_eq!(report.compact(), claude_usage::LOGIN_EXPIRED);
}

#[derive(Clone, Default)]
struct KimiServerState {
    refresh_forms: Arc<Mutex<Vec<String>>>,
}

async fn test_kimi_usage(headers: HeaderMap) -> (StatusCode, Json<Value>) {
    let accepted = headers
        .get(reqwest::header::AUTHORIZATION)
        .and_then(|value| value.to_str().ok())
        == Some("Bearer fresh-access");
    if accepted {
        (
            StatusCode::OK,
            Json(serde_json::json!({
                "limits": [{
                    "window": {"duration": 300, "timeUnit": "TIME_UNIT_MINUTE"},
                    "detail": {
                        "limit": "100",
                        "used": "25",
                        "remaining": "75",
                        "resetTime": "2026-09-22T12:22:15.593402Z"
                    }
                }],
                "usages": {
                    "limit_5h": {
                        "used_ratio": 0.25,
                        "reset_time": "2026-09-22T12:22:15Z"
                    },
                    "limit_7d": {
                        "used_ratio": 0.1,
                        "reset_time": "2026-09-29T12:22:15Z"
                    },
                    "limit_month_total": {
                        "used_ratio": 0.0056,
                        "reset_time": "2026-10-22T00:00:00Z"
                    },
                    "limit_month_code": {
                        "used_ratio": 0.002,
                        "reset_time": "2026-10-22T00:00:00Z"
                    }
                },
                "boosterWallet": {
                    "balance": {
                        "type": "BOOSTER",
                        "amount": "20000000000",
                        "amountLeft": "10000000000"
                    }
                }
            })),
        )
    } else {
        (StatusCode::UNAUTHORIZED, Json(serde_json::json!({})))
    }
}

async fn test_kimi_refresh(State(state): State<KimiServerState>, body: Bytes) -> Json<Value> {
    state
        .refresh_forms
        .lock()
        .unwrap()
        .push(String::from_utf8(body.to_vec()).unwrap());
    Json(serde_json::json!({
        "access_token": "fresh-access",
        "refresh_token": "fresh-refresh",
        "expires_in": 900,
        "scope": "kimi-code",
        "token_type": "Bearer"
    }))
}

#[tokio::test]
async fn kimi_quota_refreshes_after_unauthorized_and_retries() {
    let state = KimiServerState::default();
    let app = Router::new()
        .route("/coding/v1/usages", get(test_kimi_usage))
        .route("/api/oauth/token", post(test_kimi_refresh))
        .with_state(state.clone());
    let listener = tokio::net::TcpListener::bind("127.0.0.1:0").await.unwrap();
    let address = listener.local_addr().unwrap();
    let server = mj_core::runtime::spawn(async move {
        axum::serve(listener, app).await.unwrap();
    });

    let endpoint = format!("http://{address}");
    let environment = BTreeMap::from([
        ("KIMI_CODE_BASE_URL".into(), format!("{endpoint}/coding/v1")),
        ("KIMI_CODE_OAUTH_HOST".into(), endpoint),
    ]);
    let home = tempfile::tempdir().unwrap();
    let runtime = crate::kimi_auth::KimiRuntimeAuth::resolve(home.path(), &environment).unwrap();
    let credentials_path = runtime.credentials_path.clone();
    let environment = environment.into_iter().collect::<HashMap<_, _>>();
    tokio::fs::create_dir_all(credentials_path.parent().unwrap())
        .await
        .unwrap();
    let future_expiry = SystemTime::now()
        .duration_since(SystemTime::UNIX_EPOCH)
        .unwrap()
        .as_secs()
        + 3_600;
    tokio::fs::write(
        &credentials_path,
        serde_json::to_vec(&serde_json::json!({
            "access_token": "rejected-access",
            "refresh_token": "old-refresh",
            "expires_at": future_expiry,
            "scope": "kimi-code",
            "token_type": "Bearer",
            "expires_in": 900
        }))
        .unwrap(),
    )
    .await
    .unwrap();
    let (windows, _) = query_kimi(home.path(), &environment).await.unwrap();

    assert_eq!(windows[0].label, "5H");
    assert_eq!(windows[0].used, Some(25));
    assert_eq!(windows[0].remaining_percent, Some(75));
    assert_eq!(
        windows
            .iter()
            .map(|window| (window.label.as_str(), window.remaining_percent))
            .collect::<Vec<_>>(),
        [
            ("5H", Some(75)),
            ("Week", Some(90)),
            ("Month", Some(99)),
            ("Month code", Some(99)),
        ]
    );
    let form = {
        let forms = state.refresh_forms.lock().unwrap();
        assert_eq!(forms.len(), 1);
        url::form_urlencoded::parse(forms[0].as_bytes())
            .into_owned()
            .collect::<HashMap<_, _>>()
    };
    assert_eq!(
        form.get("grant_type").map(String::as_str),
        Some("refresh_token")
    );
    assert_eq!(
        form.get("refresh_token").map(String::as_str),
        Some("old-refresh")
    );
    let saved = read_kimi_credentials(&credentials_path).await.unwrap();
    assert_eq!(saved.access_token, "fresh-access");
    assert_eq!(saved.refresh_token, "fresh-refresh");
    assert!(!home.path().join("oauth/kimi-code.lock").exists());
    server.abort();
}

async fn test_kimi_api_key_usage(headers: HeaderMap) -> (StatusCode, Json<Value>) {
    let accepted = headers
        .get(reqwest::header::AUTHORIZATION)
        .and_then(|value| value.to_str().ok())
        == Some("Bearer profile-api-key");
    let payload = serde_json::json!({
        "usages": {
            "limit_5h": {
                "used_ratio": 0.4,
                "reset_time": "2026-09-22T12:22:15Z"
            }
        }
    });
    if accepted {
        (StatusCode::OK, Json(payload))
    } else {
        (StatusCode::UNAUTHORIZED, Json(serde_json::json!({})))
    }
}

#[tokio::test]
async fn kimi_quota_accepts_an_api_key_without_oauth_credentials() {
    let app = Router::new().route("/coding/v1/usages", get(test_kimi_api_key_usage));
    let listener = tokio::net::TcpListener::bind("127.0.0.1:0").await.unwrap();
    let address = listener.local_addr().unwrap();
    let server = mj_core::runtime::spawn(async move {
        axum::serve(listener, app).await.unwrap();
    });

    let home = tempfile::tempdir().unwrap();
    let environment = HashMap::from([
        ("KIMI_API_KEY".into(), "profile-api-key".into()),
        (
            "KIMI_CODE_BASE_URL".into(),
            format!("http://{address}/coding/v1"),
        ),
    ]);
    let (windows, _) = query_kimi(home.path(), &environment).await.unwrap();

    assert_eq!(windows.len(), 1);
    assert_eq!(windows[0].label, "5H");
    assert_eq!(windows[0].remaining_percent, Some(60));
    server.abort();
}

#[cfg(unix)]
fn process_is_gone(pid: i32) -> bool {
    // SAFETY: signal 0 only probes whether the process exists.
    unsafe { libc::kill(pid, 0) != 0 }
}

#[cfg(unix)]
#[tokio::test]
async fn dropping_a_profile_from_the_configuration_stops_its_codex_quota_client() {
    let directory = tempfile::tempdir().unwrap();
    let pid_file = directory.path().join("codex.pid");
    // A `codex app-server` stand-in: answer one quota refresh, then stay
    // alive on stdin the way the real one does between refreshes. The managed
    // launcher runs the script directly, so `$$` is the spawned process.
    crate::codex_usage::install_fake_managed_codex(
        &managed_codex_cache_root(directory.path()),
        r#"#!/bin/sh
printf '%s\n' "$$" > "$CODEX_QUOTA_TEST_PID"
IFS= read -r line || exit 0
printf '%s\n' '{"id":1,"result":{}}'
IFS= read -r line || exit 0
IFS= read -r line || exit 0
printf '%s\n' '{"id":2,"result":{"account":{"type":"chatgpt"}}}'
IFS= read -r line || exit 0
printf '%s\n' '{"id":3,"result":{"rateLimits":{"primary":{"usedPercent":25,"windowDurationMins":300}}}}'
while IFS= read -r line; do :; done
"#,
    );
    let request = QuotaRefreshRequest {
        profile_id: "codex-1".into(),
        harness: HarnessKind::Codex,
        auth_scheme: AuthScheme::NativeLogin,
        source_home: directory.path().to_path_buf(),
        environment: BTreeMap::from([
            (
                "PATH".to_owned(),
                directory.path().to_string_lossy().into_owned(),
            ),
            (
                "CODEX_QUOTA_TEST_PID".to_owned(),
                pid_file.to_string_lossy().into_owned(),
            ),
        ]),
        cwd: directory.path().to_path_buf(),
        codex_source: CodexQuotaSource::ChatGptLogin,
        opencode_usage_priced: false,
    };

    let mut quotas = QuotaManager {
        cache_root: Some(managed_codex_cache_root(directory.path())),
        ..QuotaManager::default()
    };
    quotas.refresh_profiles(vec![request], |_| async {}).await;

    assert_eq!(
        quotas.reports()["codex-1"].error,
        None,
        "the stand-in app-server must answer the quota query"
    );
    let pid = std::fs::read_to_string(&pid_file)
        .unwrap()
        .trim()
        .parse::<i32>()
        .unwrap();
    assert!(
        !process_is_gone(pid),
        "the app-server child is cached between refreshes"
    );

    // The profile leaves the configuration, so the next batch no longer
    // carries it.
    quotas.refresh_profiles(Vec::new(), |_| async {}).await;

    assert!(
        process_is_gone(pid),
        "a profile removed from the configuration must not leave its `codex app-server` child running"
    );
    quotas.shutdown().await;
}

#[test]
fn reset_time_normalization_uses_24_hour_month_day_format() {
    let paris = FixedOffset::east_opt(2 * 3_600).expect("offset");
    let reset = paris
        .with_ymd_and_hms(2026, 6, 17, 16, 49, 0)
        .single()
        .expect("instant");
    assert_eq!(format_reset_label(reset), "16:49 Jun 17");
    assert_eq!(
        normalize_reset_text("Jun 17 at 4:49pm").as_deref(),
        Some("16:49 Jun 17")
    );
}

#[test]
fn reset_timestamp_accepts_seconds_and_milliseconds() {
    let seconds = 1_781_712_540_f64;
    assert_eq!(
        format_reset_local(seconds),
        format_reset_local(seconds * 1_000.0)
    );
    assert_eq!(
        format_reset_local(seconds),
        format_reset_local_seconds(seconds as i64)
    );
}

#[test]
fn time_only_reset_is_rendered_as_the_next_datetime() {
    let zone = FixedOffset::west_opt(5 * 3_600).expect("offset");
    let now = zone
        .with_ymd_and_hms(2026, 8, 10, 14, 0, 0)
        .single()
        .expect("now");
    assert_eq!(
        normalize_reset_at("3:30 PM (America/Chicago)", now)
            .map(format_reset_label)
            .as_deref(),
        Some("15:30 Aug 10")
    );
    assert_eq!(
        normalize_reset_at("at 1pm (America/Chicago)", now)
            .map(format_reset_label)
            .as_deref(),
        Some("13:00 Aug 11")
    );
}

#[test]
fn claude_comma_separated_reset_is_normalized() {
    let zone = FixedOffset::west_opt(5 * 3_600).expect("offset");
    let now = zone
        .with_ymd_and_hms(2026, 8, 11, 7, 0, 0)
        .single()
        .expect("now");
    assert_eq!(
        normalize_reset_at("Aug 14, 4am (America/Chicago)", now)
            .map(format_reset_label)
            .as_deref(),
        Some("04:00 Aug 14")
    );
}

/// R9-1: only the daemon holds the database writer, and its own quota
/// refreshes keep the reset-time cache. The dashboard refreshes quota for its
/// own display and used to try the write anyway, logging "could not preserve
/// quota reset times" at warning level on every refresh.
///
/// This runs alone in a child process. The writer is process-wide, and a
/// thread's own subscriber can miss an event from a callsite that a parallel
/// test reaches first.
// Hard-won: b1ba33fb: dashboard refresh wrote the quota cache without owning the database writer
#[test]
fn only_the_process_with_the_database_writer_keeps_quota_reset_times() {
    const CHILD: &str = "MJ_QUOTA_RESET_CACHE_TEST_CHILD";
    if std::env::var_os(CHILD).is_none() {
        let root = tempfile::tempdir().unwrap();
        crate::test_isolation::IsolatedTest::new(crate::test_isolation::test_name(
            module_path!(),
            "only_the_process_with_the_database_writer_keeps_quota_reset_times",
        ))
        .env(CHILD, "1")
        .isolated_store(root.path())
        .run();
        return;
    }
    let home = tempfile::tempdir().unwrap();
    // A provider without a quota endpoint gives a successful report without
    // any network, and a successful report is what the cache keeps.
    let request = QuotaRefreshRequest::for_profile(
        "other",
        &zai_profile(home.path(), "https://example.invalid/v1"),
        home.path().to_path_buf(),
    );
    let identity = request.cache_identity();
    let runtime = tokio::runtime::Builder::new_current_thread()
        .enable_all()
        .build()
        .unwrap();

    // The dashboard: no writer.
    let log = crate::test_log::CapturedLog::default();
    let outcome = {
        let _default = tracing::subscriber::set_default(log.clone());
        runtime
            .block_on(refresh_profile_with_cache_root(request.clone(), None, None))
            .0
    };
    assert_eq!(outcome.report.error, None);
    let warnings = log.at_or_above(tracing::Level::WARN);
    assert!(warnings.is_empty(), "no warning expected: {warnings:#?}");
    assert!(
        log.events().iter().any(|(level, text)| {
            *level == tracing::Level::DEBUG
                && text.contains("leaving quota history and reset times")
        }),
        "the skipped write is still visible at debug level: {:#?}",
        log.events()
    );

    // The daemon: it holds the writer, and its refresh keeps the reset times.
    let _writer = crate::database::install_isolated_test_writer();
    assert_eq!(crate::database::load_quota_cache(&identity).unwrap(), None);
    let outcome = runtime
        .block_on(refresh_profile_with_cache_root(request, None, None))
        .0;
    assert_eq!(outcome.report.error, None);
    assert_eq!(
        crate::database::load_quota_cache(&identity).unwrap(),
        Some(outcome.report)
    );
    let connection = rusqlite::Connection::open_with_flags(
        crate::database::database_path(),
        rusqlite::OpenFlags::SQLITE_OPEN_READ_ONLY,
    )
    .unwrap();
    assert_eq!(
        connection
            .query_row("SELECT count(*) FROM quota_history", [], |row| row
                .get::<_, usize>(0))
            .unwrap(),
        1
    );
}

/// An OpenCode credential database with one row, matching the shape
/// `opencode_logins` reads.
fn write_opencode_login(home: &Path, integration: &str, value: &str) {
    let data = home.join(".data/opencode");
    std::fs::create_dir_all(&data).unwrap();
    let connection = rusqlite::Connection::open(data.join("opencode.db")).unwrap();
    connection
        .execute_batch(
            "CREATE TABLE credential (id text PRIMARY KEY, integration_id text, label text NOT NULL, \
             value text NOT NULL, connector_id text, method_id text, active integer, \
             time_created integer NOT NULL, time_updated integer NOT NULL)",
        )
        .unwrap();
    connection
        .execute(
            "INSERT INTO credential VALUES ('cred_1', ?1, 'login', ?2, NULL, NULL, 1, 1, 1)",
            rusqlite::params![integration, value],
        )
        .unwrap();
}

#[tokio::test]
async fn opencode_reports_api_for_a_profile_signed_in_only_with_a_stored_api_key() {
    let home = tempfile::tempdir().unwrap();
    write_opencode_login(home.path(), "openrouter", r#"{"type":"key","key":"sk-1"}"#);
    let profile = HarnessProfile {
        enabled: true,
        ..HarnessProfile::new(HarnessKind::OpenCode, home.path().to_path_buf())
    };
    let request = QuotaRefreshRequest::for_profile("ds8bit", &profile, home.path().to_path_buf());
    assert!(
        request.opencode_usage_priced,
        "a stored login that is itself a plain API key is still billed by usage"
    );
    let (outcome, _) = refresh_profile_with_cache_root(request, None, None).await;
    assert_eq!(outcome.report.extra.as_deref(), Some(API_LABEL));
}

#[tokio::test]
async fn opencode_stays_unreported_when_a_stored_login_is_oauth() {
    let home = tempfile::tempdir().unwrap();
    write_opencode_login(
        home.path(),
        "anthropic",
        r#"{"type":"oauth","refresh":"r","access":"a","expires":1}"#,
    );
    let profile = HarnessProfile {
        enabled: true,
        environment: [("OPENROUTER_API_KEY".to_owned(), "sk-env".to_owned())]
            .into_iter()
            .collect(),
        ..HarnessProfile::new(HarnessKind::OpenCode, home.path().to_path_buf())
    };
    let request = QuotaRefreshRequest::for_profile("mixed", &profile, home.path().to_path_buf());
    assert!(
        !request.opencode_usage_priced,
        "an OAuth login leaves billing unknown even beside an environment key for another provider"
    );
    let (outcome, _) = refresh_profile_with_cache_root(request, None, None).await;
    assert_eq!(outcome.report.extra.as_deref(), Some(NOT_REPORTED_LABEL));
}
