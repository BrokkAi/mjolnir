mod common;

use std::process::Command;

fn mcp(root: &std::path::Path, args: &[&str]) -> std::process::Output {
    let mut command = Command::new(env!("CARGO_BIN_EXE_mj"));
    common::own_test_daemons(&mut command)
        .args(args)
        .env("MJ_CONFIG_DIR", root.join("config"))
        .env("MJ_DATA_DIR", root.join("data"))
        .env_remove("MJ_INSTANCE");
    mj_core::subprocess::run_with_input(&mut command, &[]).unwrap()
}

#[test]
fn configured_mcp_servers_round_trip_through_the_cli() {
    let root = tempfile::tempdir().unwrap();
    let output = mcp(
        root.path(),
        &[
            "mcp",
            "add",
            "context7",
            "--env",
            "CONTEXT7_API_KEY=literal",
            "--env-from-secret",
            "CONTEXT7_SECRET",
            "--",
            "npx",
            "-y",
            "@upstash/context7-mcp",
        ],
    );
    assert!(
        output.status.success(),
        "{}",
        String::from_utf8_lossy(&output.stderr)
    );

    let output = mcp(root.path(), &["mcp", "list", "--json"]);
    assert!(
        output.status.success(),
        "{}",
        String::from_utf8_lossy(&output.stderr)
    );
    let servers: serde_json::Value = serde_json::from_slice(&output.stdout).unwrap();
    assert_eq!(
        servers,
        serde_json::json!([{
            "name": "context7",
            "command": "npx",
            "args": ["-y", "@upstash/context7-mcp"],
            "env": ["CONTEXT7_API_KEY", "CONTEXT7_SECRET"],
        }])
    );

    let written = std::fs::read_to_string(root.path().join("config/config.toml")).unwrap();
    assert!(
        written.contains("from_secret = \"CONTEXT7_SECRET\""),
        "{written}"
    );
    assert!(written.contains("literal"), "{written}");

    let output = mcp(root.path(), &["mcp", "remove", "context7"]);
    assert!(
        output.status.success(),
        "{}",
        String::from_utf8_lossy(&output.stderr)
    );
    let output = mcp(root.path(), &["mcp", "list"]);
    assert!(String::from_utf8_lossy(&output.stdout).contains("no configured MCP servers"));

    let output = mcp(root.path(), &["mcp", "add", "mj-agents", "--", "false"]);
    assert!(!output.status.success());
    assert!(
        String::from_utf8_lossy(&output.stderr).contains("reserved by Mjolnir"),
        "{}",
        String::from_utf8_lossy(&output.stderr)
    );
}
