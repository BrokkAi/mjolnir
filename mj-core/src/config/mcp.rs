//! The `[mcp]` section: MCP servers every new session receives.
//!
//! A configured server is a stdio MCP server the person added to Mjolnir
//! rather than to one harness profile. It reaches Claude and Kimi through
//! their staged profile files and every other harness over ACP; the delivery
//! decision lives in [`crate::worker_launch::ReviewMcpDelivery`].

use std::collections::BTreeMap;
use std::path::PathBuf;

use anyhow::{Result, bail};
use serde::{Deserialize, Serialize};

use super::Environment;
use crate::worker_launch::ReviewMcpServer;

/// Names Mjolnir's own servers use. A configured server may not take one,
/// because two servers with the same name would collide in every harness.
/// `LEGACY_CLAUDE_MCP_SERVER` stays reserved while launches clean up old entries.
pub const RESERVED_MCP_SERVER_NAMES: [&str; 5] = [
    crate::subagent::SUBAGENT_MCP_SERVER,
    crate::subagent::REVIEW_MCP_SERVER,
    crate::util_mcp::UTIL_MCP_SERVER,
    crate::util_mcp::LEGACY_CLAUDE_MCP_SERVER,
    crate::worker_launch::MEMORY_MCP_SERVER,
];

/// The `[mcp]` section.
#[derive(Debug, Clone, Default, PartialEq, Eq, Serialize, Deserialize)]
#[serde(default)]
pub struct McpConfig {
    /// Servers keyed by the name each harness namespaces its tools under.
    #[serde(default, skip_serializing_if = "BTreeMap::is_empty")]
    pub servers: BTreeMap<String, McpServerConfig>,
}

impl McpConfig {
    pub fn is_empty(&self) -> bool {
        self.servers.is_empty()
    }

    /// Refuse a name or command that would make the server unusable or that
    /// would collide with one of Mjolnir's own servers.
    pub fn validate(&self) -> Result<()> {
        for (name, server) in &self.servers {
            validate_name(name)?;
            if server.command.as_os_str().is_empty() {
                bail!("mcp server {name:?} needs a non-empty command");
            }
        }
        Ok(())
    }

    /// The servers as a worker launch carries them, in name order.
    ///
    /// An environment reference that did not resolve is left out of the
    /// values and logged. A missing secret must not stop the session from
    /// starting: the harness starts the server it can.
    pub fn launch_servers(&self) -> Vec<ReviewMcpServer> {
        self.servers
            .iter()
            .map(|(name, server)| {
                if let Err(error) = server.env.ensure_resolved() {
                    tracing::warn!(
                        server = %name,
                        %error,
                        "MCP server environment did not resolve; starting it without those variables"
                    );
                }
                server.to_launch(name.clone())
            })
            .collect()
    }
}

/// One configured stdio MCP server.
#[derive(Debug, Clone, Default, PartialEq, Eq, Serialize, Deserialize)]
#[serde(default)]
pub struct McpServerConfig {
    /// Executable name or absolute path the harness runs.
    pub command: PathBuf,
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub args: Vec<String>,
    /// Environment values, which may name a secret or an inherited variable.
    #[serde(default, skip_serializing_if = "Environment::is_empty")]
    pub env: Environment,
}

impl McpServerConfig {
    fn to_launch(&self, name: String) -> ReviewMcpServer {
        ReviewMcpServer {
            name,
            command: self.command.clone(),
            args: self.args.clone(),
            env: self.env.resolved().clone(),
        }
    }
}

pub(crate) fn validate_name(name: &str) -> Result<()> {
    if name.is_empty() {
        bail!("an MCP server needs a name");
    }
    if name.len() > 64 {
        bail!("mcp server name {name:?} is longer than 64 bytes");
    }
    if !name
        .bytes()
        .all(|byte| byte.is_ascii_alphanumeric() || matches!(byte, b'-' | b'_'))
    {
        bail!("mcp server {name:?} may only use ASCII letters, digits, '-', and '_'");
    }
    if RESERVED_MCP_SERVER_NAMES.contains(&name) {
        bail!("mcp server name {name:?} is reserved by Mjolnir");
    }
    Ok(())
}
