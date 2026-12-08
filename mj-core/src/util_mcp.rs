//! Selective utility capabilities and the worker-local JSON-line protocol.
use crate::config::HarnessKind;
use serde::{Deserialize, Serialize};
use std::path::Path;

pub const UTIL_MCP_SERVER: &str = "mj-util";
pub const LEGACY_CLAUDE_MCP_SERVER: &str = "mj-claude";

/// The tools the GitHub subscription capability offers.
pub const GITHUB_SUBSCRIBE_TOOLS: [&str; 3] =
    ["gh_subscribe", "gh_unsubscribe", "gh_subscriptions"];

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum UtilMcpCapability {
    WebFetch,
    Monitor,
    Cron,
    ScheduleWakeup,
    GithubSubscribe,
}

#[derive(Debug, Clone, PartialEq, Eq)]
pub struct UtilMcpCapabilities {
    capabilities: Vec<UtilMcpCapability>,
}

impl UtilMcpCapabilities {
    pub fn for_harness(harness: HarnessKind) -> Self {
        Self::for_launch(harness, false)
    }
    pub fn for_launch(harness: HarnessKind, github_subscribe: bool) -> Self {
        use UtilMcpCapability::*;
        let mut result = Self {
            capabilities: match harness {
                HarnessKind::Claude | HarnessKind::Mcode => vec![],
                HarnessKind::Codex => vec![WebFetch, Monitor, Cron, ScheduleWakeup],
                HarnessKind::Antigravity => vec![WebFetch, Monitor],
                HarnessKind::OpenCode | HarnessKind::Dsh | HarnessKind::Grok => {
                    vec![Monitor, Cron, ScheduleWakeup]
                }
                HarnessKind::Kimi => vec![Monitor, ScheduleWakeup],
                HarnessKind::Muse | HarnessKind::MuseNative => vec![ScheduleWakeup],
            },
        };
        if github_subscribe {
            result.capabilities.push(GithubSubscribe);
        }
        result
    }
    pub fn is_empty(&self) -> bool {
        self.capabilities.is_empty()
    }
    pub fn contains(&self, capability: UtilMcpCapability) -> bool {
        self.capabilities.contains(&capability)
    }
    pub fn capabilities(&self) -> &[UtilMcpCapability] {
        &self.capabilities
    }
    pub fn tool_names(&self) -> Vec<&'static str> {
        self.capabilities
            .iter()
            .flat_map(|capability| match capability {
                UtilMcpCapability::WebFetch => &["web_fetch"][..],
                UtilMcpCapability::Monitor => &["monitor", "monitor_stop", "monitor_list"][..],
                UtilMcpCapability::Cron => &["cron_create", "cron_list", "cron_delete"][..],
                UtilMcpCapability::ScheduleWakeup => &["schedule_wakeup"][..],
                UtilMcpCapability::GithubSubscribe => &GITHUB_SUBSCRIBE_TOOLS[..],
            })
            .copied()
            .collect()
    }
    pub fn supports_tool(&self, name: &str) -> bool {
        self.tool_names().contains(&name)
    }
    pub fn server_args(socket: &Path, harness: HarnessKind, github_subscribe: bool) -> Vec<String> {
        let mut args: Vec<String> = [
            "worker",
            "util-mcp",
            "--socket",
            &socket.to_string_lossy(),
            "--harness",
            harness.id(),
        ]
        .map(str::to_owned)
        .into();
        if github_subscribe {
            args.push("--github-subscribe".into());
        }
        args
    }
}

#[derive(Debug, Clone, Serialize, Deserialize)]
pub struct UtilMcpRpcRequest {
    pub tool: String,
    pub arguments: serde_json::Value,
}

#[derive(Debug, Clone, Serialize, Deserialize)]
pub struct UtilMcpRpcResponse {
    pub ok: bool,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub result: Option<serde_json::Value>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub error: Option<String>,
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn launch_capabilities_and_arguments_follow_subscription_gate() {
        for harness in [
            HarnessKind::Claude,
            HarnessKind::Codex,
            HarnessKind::Antigravity,
            HarnessKind::OpenCode,
            HarnessKind::Dsh,
            HarnessKind::Grok,
            HarnessKind::Kimi,
            HarnessKind::Muse,
            HarnessKind::Mcode,
        ] {
            let without = UtilMcpCapabilities::for_launch(harness, false);
            let with = UtilMcpCapabilities::for_launch(harness, true);
            for tool in GITHUB_SUBSCRIBE_TOOLS {
                assert!(!without.supports_tool(tool));
                assert!(with.supports_tool(tool));
            }
            assert_eq!(
                with.tool_names().len(),
                without.tool_names().len() + GITHUB_SUBSCRIBE_TOOLS.len()
            );
            assert!(
                !UtilMcpCapabilities::server_args(Path::new("/socket"), harness, false)
                    .contains(&"--github-subscribe".to_owned())
            );
            assert!(
                UtilMcpCapabilities::server_args(Path::new("/socket"), harness, true)
                    .contains(&"--github-subscribe".to_owned())
            );
        }
        assert!(UtilMcpCapabilities::for_launch(HarnessKind::Claude, false).is_empty());
        assert_eq!(
            UtilMcpCapabilities::for_launch(HarnessKind::Claude, true).tool_names(),
            GITHUB_SUBSCRIBE_TOOLS
        );
    }
}
