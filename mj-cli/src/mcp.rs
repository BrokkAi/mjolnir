//! `mj mcp`: manage the stdio MCP servers every new session receives.

use std::path::PathBuf;

use anyhow::{Context, Result, bail};
use clap::{Args, Subcommand};
use mj_core::config::{Config, Environment, EnvironmentValue, McpServerConfig};

#[derive(Debug, Args)]
pub(crate) struct McpArgs {
    #[command(subcommand)]
    command: McpCommand,
}

#[derive(Debug, Subcommand)]
enum McpCommand {
    /// Add a stdio MCP server to every new session.
    Add(AddArgs),
    /// List the configured MCP servers.
    List(ListArgs),
    /// Remove a configured MCP server by name.
    Remove(RemoveArgs),
}

#[derive(Debug, Args)]
pub(crate) struct AddArgs {
    /// Name the harness namespaces this server's tools under.
    name: String,
    /// Literal environment entry, as KEY=VALUE. Repeatable.
    #[arg(long = "env", value_name = "KEY=VALUE")]
    env: Vec<String>,
    /// Pass an inherited variable through, as KEY or KEY=SOURCE. Repeatable.
    #[arg(long = "env-from-env", value_name = "KEY[=SOURCE]")]
    env_from_env: Vec<String>,
    /// Read a variable from secrets.toml, as KEY or KEY=SECRET. Repeatable.
    #[arg(long = "env-from-secret", value_name = "KEY[=SECRET]")]
    env_from_secret: Vec<String>,
    /// Executable and arguments, after `--`.
    #[arg(required = true, trailing_var_arg = true, allow_hyphen_values = true)]
    command: Vec<String>,
}

#[derive(Debug, Args)]
pub(crate) struct ListArgs {
    /// Print a JSON array instead of one line per server.
    #[arg(long)]
    json: bool,
}

#[derive(Debug, Args)]
pub(crate) struct RemoveArgs {
    /// Server name to remove.
    name: String,
}

pub(crate) fn run(args: McpArgs) -> Result<()> {
    match args.command {
        McpCommand::Add(args) => add(args),
        McpCommand::List(args) => list(args),
        McpCommand::Remove(args) => remove(args),
    }
}

fn add(args: AddArgs) -> Result<()> {
    let AddArgs {
        name,
        env,
        env_from_env,
        env_from_secret,
        command,
    } = args;
    let mut command = command;
    if command.first().is_some_and(|word| word == "--") {
        command.remove(0);
    }
    let (program, arguments) = command
        .split_first()
        .context("an MCP server needs a command after `--`")?;
    let mut sources = std::collections::BTreeMap::new();
    for entry in env {
        let (key, value) = entry
            .split_once('=')
            .with_context(|| format!("--env {entry:?} must be KEY=VALUE"))?;
        insert_env(
            &mut sources,
            key,
            EnvironmentValue::Literal(value.to_owned()),
        )?;
    }
    for entry in env_from_env {
        let (key, source) = entry
            .split_once('=')
            .unwrap_or((entry.as_str(), entry.as_str()));
        insert_env(
            &mut sources,
            key,
            EnvironmentValue::FromEnv(source.to_owned()),
        )?;
    }
    for entry in env_from_secret {
        let (key, secret) = entry
            .split_once('=')
            .unwrap_or((entry.as_str(), entry.as_str()));
        insert_env(
            &mut sources,
            key,
            EnvironmentValue::FromSecret(secret.to_owned()),
        )?;
    }
    let server = McpServerConfig {
        command: PathBuf::from(program),
        args: arguments.to_vec(),
        env: Environment::from_sources(sources),
    };
    Config::update(|config| {
        if config.mcp.servers.contains_key(&name) {
            bail!(
                "an MCP server named {name:?} is already configured; remove it first with `mj mcp remove {name}`"
            );
        }
        config.mcp.servers.insert(name.clone(), server.clone());
        Ok(())
    })?;
    println!("added MCP server {name}");
    println!(
        "New sessions receive it; apply it to a running session with `mj restart <session>` or to a stopped one with `mj resume <session>`."
    );
    Ok(())
}

fn insert_env(
    sources: &mut std::collections::BTreeMap<String, EnvironmentValue>,
    key: &str,
    value: EnvironmentValue,
) -> Result<()> {
    if key.is_empty() {
        bail!("an MCP server environment entry needs a name");
    }
    if sources.contains_key(key) {
        bail!("environment variable {key:?} is given more than once");
    }
    sources.insert(key.to_owned(), value);
    Ok(())
}

fn list(args: ListArgs) -> Result<()> {
    let config = Config::load()?;
    if args.json {
        let servers = config
            .mcp
            .servers
            .iter()
            .map(|(name, server)| {
                serde_json::json!({
                    "name": name,
                    "command": server.command,
                    "args": server.args,
                    "env": server.env.sources().keys().collect::<Vec<_>>(),
                })
            })
            .collect::<Vec<_>>();
        println!("{}", serde_json::to_string(&servers)?);
        return Ok(());
    }
    if config.mcp.servers.is_empty() {
        println!("no configured MCP servers");
        return Ok(());
    }
    for (name, server) in &config.mcp.servers {
        let mut line = String::new();
        line.push_str(name);
        line.push('\t');
        line.push_str(&server.command.to_string_lossy());
        for argument in &server.args {
            line.push(' ');
            line.push_str(argument);
        }
        if !server.env.is_empty() {
            line.push_str("\tenv ");
            line.push_str(
                &server
                    .env
                    .sources()
                    .keys()
                    .cloned()
                    .collect::<Vec<_>>()
                    .join(","),
            );
        }
        println!("{line}");
    }
    Ok(())
}

fn remove(args: RemoveArgs) -> Result<()> {
    let name = args.name;
    Config::update(|config| {
        if config.mcp.servers.remove(&name).is_none() {
            let configured = config
                .mcp
                .servers
                .keys()
                .cloned()
                .collect::<Vec<_>>()
                .join(", ");
            if configured.is_empty() {
                bail!("no MCP server named {name:?} is configured; none are configured");
            }
            bail!("no MCP server named {name:?} is configured; configured: {configured}");
        }
        Ok(())
    })?;
    println!("removed MCP server {name}");
    println!(
        "Apply the change to a running session with `mj restart <session>` or to a stopped one with `mj resume <session>`."
    );
    Ok(())
}
