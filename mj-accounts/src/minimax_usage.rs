//! MiniMax M Plan subscription windows, read with the profile's API key.

use std::collections::HashMap;
use std::time::Duration;

use crate::quota::{QuotaWindow, format_reset_local_seconds};
use anyhow::{Context, Result, bail};
use serde::Deserialize;

const URL: &str = "https://www.minimax.io/v1/token_plan/remains";

#[derive(Deserialize)]
struct Response {
    base_resp: BaseResponse,
    model_remains: Vec<ModelRemain>,
}

#[derive(Deserialize)]
struct BaseResponse {
    status_code: i64,
}

#[derive(Deserialize)]
struct ModelRemain {
    model_name: Option<String>,
    current_interval_status: Option<i64>,
    current_interval_remaining_percent: Option<u8>,
    start_time: Option<i64>,
    end_time: Option<i64>,
    current_weekly_status: Option<i64>,
    current_weekly_remaining_percent: Option<u8>,
    weekly_start_time: Option<i64>,
    weekly_end_time: Option<i64>,
}

pub async fn query(environment: &HashMap<String, String>) -> Result<Vec<QuotaWindow>> {
    let key = environment.get("MINIMAX_API_KEY").filter(|key| !key.trim().is_empty())
        .context("MiniMax M Plan quota needs MINIMAX_API_KEY in the profile environment; configure it from secrets.toml or export it and restart the daemon")?;
    let client = reqwest::Client::builder()
        .timeout(Duration::from_secs(8))
        .redirect(reqwest::redirect::Policy::none())
        .build()
        .context("build MiniMax quota client")?;
    let response = client
        .get(URL)
        .bearer_auth(key)
        .header(reqwest::header::CONTENT_TYPE, "application/json")
        .send()
        .await
        .map_err(|error| {
            if error.is_timeout() {
                anyhow::anyhow!("MiniMax quota request timed out")
            } else {
                anyhow::anyhow!("MiniMax quota request failed")
            }
        })?;
    if response.status() == reqwest::StatusCode::TOO_MANY_REQUESTS {
        return Err(crate::quota::RateLimited {
            retry_after: mj_core::retry_after::retry_after_header(response.headers()),
        }
        .into());
    }
    if response.status() != reqwest::StatusCode::OK {
        bail!("MiniMax quota request returned HTTP {}", response.status());
    }
    let body = response
        .bytes()
        .await
        .context("read MiniMax quota response")?;
    parse_windows(&body)
}

fn parse_windows(body: &[u8]) -> Result<Vec<QuotaWindow>> {
    let response: Response =
        serde_json::from_slice(body).context("decode MiniMax quota response")?;
    if response.base_resp.status_code != 0 {
        bail!(
            "MiniMax quota service rejected the request (code {})",
            response.base_resp.status_code
        );
    }
    // Prefer the shared general allowance if the API returns per-model rows too.
    let row = response
        .model_remains
        .iter()
        .find(|row| row.model_name.as_deref() == Some("general"))
        .or_else(|| response.model_remains.first());
    let Some(row) = row else {
        return Ok(Vec::new());
    };
    let mut windows = Vec::new();
    for (label, scope, status, percent, start, end) in [
        // MiniMax's usage rules: M4 (and image and video models) count only
        // toward the weekly limit; every other model counts toward both.
        (
            "5H",
            Some("minimax,!m4"),
            row.current_interval_status,
            row.current_interval_remaining_percent,
            row.start_time,
            row.end_time,
        ),
        (
            "Week",
            None,
            row.current_weekly_status,
            row.current_weekly_remaining_percent,
            row.weekly_start_time,
            row.weekly_end_time,
        ),
    ] {
        if status.is_none() || status == Some(3) {
            continue;
        }
        let percent = percent.context("MiniMax quota window is missing remaining percentage")?;
        if percent > 100 {
            bail!("MiniMax quota percentage exceeds 100");
        }
        let start = start.context("MiniMax quota window is missing start time")?;
        let end = end.context("MiniMax quota window is missing end time")?;
        let duration = end
            .checked_sub(start)
            .filter(|duration| *duration > 0)
            .context("invalid MiniMax quota window times")?;
        let reset = end / 1000;
        windows.push(QuotaWindow {
            label: label.to_owned(),
            remaining_percent: Some(percent),
            duration_seconds: Some(duration / 1000),
            model_scope: scope.map(str::to_owned),
            used: None,
            limit: None,
            resets: format_reset_local_seconds(reset),
            resets_at_epoch_seconds: Some(reset),
        });
    }
    Ok(windows)
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn minimax_quota_real_response_windows_and_errors() {
        let fixture = include_str!("fixtures/minimax-plan-remains.json");
        let mut body: serde_json::Value = serde_json::from_str(fixture).unwrap();
        let report = crate::quota::minimax_profile_quota(
            "mcode-test".into(),
            0,
            parse_windows(fixture.as_bytes()).unwrap(),
        );
        let windows = report.windows;
        assert_eq!(windows.len(), 2);
        assert_eq!(windows[0].remaining_percent, Some(99));
        assert_eq!(windows[0].duration_seconds, Some(18000));
        assert_eq!(windows[0].resets_at_epoch_seconds, Some(1796348427));
        assert!(windows[0].applies_to_model("MiniMax-M3.1-Flash"));
        assert!(windows[0].applies_to_model("MiniMax-M3"));
        assert!(!windows[0].applies_to_model("MiniMax-M4"));
        assert!(!windows[0].applies_to_model("m:minimax:MiniMax-M4:v:thinking"));
        assert_eq!(windows[1].duration_seconds, Some(604800));
        assert_eq!(windows[1].remaining_percent, Some(99));
        assert_eq!(windows[1].resets_at_epoch_seconds, Some(1796926537));
        assert_eq!(windows[1].model_scope, None);
        body["model_remains"][0]["current_interval_status"] = 3.into();
        assert_eq!(parse_windows(body.to_string().as_bytes()).unwrap().len(), 1);
        body["base_resp"]["status_code"] = 1004.into();
        assert!(parse_windows(body.to_string().as_bytes()).is_err());
        assert!(parse_windows(br#"{"base_resp":{"status_code":0}}"#).is_err());
    }

    #[tokio::test]
    #[ignore = "requires an M Plan key and network"]
    async fn minimax_quota_live() {
        let key = std::env::var("MJ_MINIMAX_TEST_KEY").unwrap();
        let windows = query(&HashMap::from([("MINIMAX_API_KEY".into(), key)]))
            .await
            .unwrap();
        println!("{windows:?}");
    }
}
