//! Stdio bridge for the worker's selective utility tools.
use anyhow::{Context, Result};
use mj_core::config::HarnessKind;
use mj_core::util_mcp::{
    UTIL_MCP_SERVER, UtilMcpCapabilities, UtilMcpRpcRequest, UtilMcpRpcResponse,
};
use serde_json::{Value, json};
use std::{io, path::Path};

pub fn serve_stdio(socket: &Path, harness: HarnessKind, github_subscribe: bool) -> Result<()> {
    serve(
        socket,
        harness,
        github_subscribe,
        io::stdin().lock(),
        io::stdout(),
    )
}

fn serve<R: io::BufRead, W: io::Write + Send + Sync + 'static>(
    socket: &Path,
    harness: HarnessKind,
    github_subscribe: bool,
    reader: R,
    writer: W,
) -> Result<()> {
    let capabilities = UtilMcpCapabilities::for_launch(harness, github_subscribe);
    let names = capabilities.tool_names();
    let instructions = format!(
        "Worker utility tools: {}. Background notifications are delivered to this session.",
        names.join(", ")
    );
    let socket = socket.to_path_buf();
    crate::mcp_stdio::serve(
        reader,
        writer,
        crate::mcp_stdio::McpServer {
            name: UTIL_MCP_SERVER,
            instructions: Some(instructions),
            tools: names.into_iter().map(definition).collect(),
            progress_interval: crate::mcp_stdio::PROGRESS_INTERVAL,
            call: move |params: Option<&Value>, _: &crate::mcp_stdio::Progress| {
                let result = (|| {
                    let params = params.context("tools/call is missing params")?;
                    let name = params["name"].as_str().context("tool name is missing")?;
                    anyhow::ensure!(
                        capabilities.supports_tool(name),
                        "tool {name} is not enabled for {}",
                        harness.id()
                    );
                    request(
                        &socket,
                        &UtilMcpRpcRequest {
                            tool: name.into(),
                            arguments: params
                                .get("arguments")
                                .cloned()
                                .unwrap_or_else(|| json!({})),
                        },
                    )
                })();
                Ok(match result {
                    Ok(response) if response.ok => (response.result.unwrap_or(Value::Null), false),
                    Ok(response) => (
                        json!({"error": response.error.unwrap_or_else(|| "worker tool failed".into())}),
                        true,
                    ),
                    Err(error) => (json!({"error": format!("{error:#}")}), true),
                })
            },
        },
    )
}

#[cfg(unix)]
fn request(socket: &Path, request: &UtilMcpRpcRequest) -> Result<UtilMcpRpcResponse> {
    // Web fetch has a 30s HTTP deadline; the GitHub subscription tools share
    // the sub-agent worker/daemon reply budget (120s) so the worker's own
    // deadline fires first. Local control calls answer immediately.
    let timeout = match request.tool.as_str() {
        "gh_subscribe" | "gh_unsubscribe" | "gh_subscriptions" => {
            crate::subagent_mcp::REPLY_TIMEOUT
        }
        "web_fetch" => std::time::Duration::from_secs(60),
        _ => std::time::Duration::from_secs(15),
    };
    crate::mcp_stdio::socket_request(socket, request, "mj-util", timeout)?
        .context("mj-util worker reply timed out")
}

#[cfg(not(unix))]
fn request(_: &Path, _: &UtilMcpRpcRequest) -> Result<UtilMcpRpcResponse> {
    anyhow::bail!("mj-util worker sockets require Unix")
}

fn definition(name: &str) -> Value {
    let (description, properties, required) = match name {
        "gh_subscribe" => (
            "Subscribe this session to GitHub activity. Give exactly one of `target` or `query`. With `target`, you are notified of future comments, reviews, and pull request state changes (merged, closed, reopened) on that issue or pull request — the same notifications delivered for items this session creates. With `query`, you are notified once for each issue or pull request created after you subscribe, the first time it matches a GitHub search of one of this session's GitHub repositories (a new issue that gains a matching label later is reported then); items that existed when you subscribed are never reported, and other repositories are refused. A query supports repo:owner/name, is:issue, is:pr, is:open, is:closed, author:, -author:, assignee:, -assignee:, no:assignee, label: (repeat for all, or comma-separate for any), -label:, no:label, in:title, in:body, plain words and \"quoted phrases\" matched as whole words in the title and body; anything else, including org:, milestone:, created:, OR and comment text, is refused. With `follow`, each reported item is also followed for comments as `target` would. A query subscription lasts until you cancel it with gh_unsubscribe; gh_subscriptions lists them.",
            json!({
                "target":{"type":"string","description":"GitHub issue or pull request URL (e.g. https://github.com/owner/repo/pull/123), owner/repo#123, or #123 when this session has a single GitHub repository."},
                "query":{"type":"string","description":"GitHub issue search text such as `is:issue label:bug crash`, or a github.com issues or pulls search URL copied from the browser. Uses repo:owner/name naming one of this session's GitHub repositories, or the session's single GitHub repository when omitted."},
                "follow":{"type":"boolean","default":false,"description":"With `query`: also follow each reported item for comments and state changes."}
            }),
            vec![],
        ),
        "gh_unsubscribe" => (
            "Cancel a GitHub query subscription made with gh_subscribe(query).",
            json!({"subscription_id":{"type":"string","description":"The subscription id, such as ghq-1, returned by gh_subscribe or listed by gh_subscriptions."}}),
            vec!["subscription_id"],
        ),
        "gh_subscriptions" => (
            "List this session's GitHub query subscriptions.",
            json!({}),
            vec![],
        ),
        "web_fetch" => (
            "Fetch an HTTP(S) URL as Markdown, text, or raw content with character paging.",
            json!({
                "url":{"type":"string","description":"HTTP or HTTPS URL to read."},
                "format":{"type":"string","enum":["markdown","text","raw"],"default":"markdown","description":"Output representation."},
                "offset":{"type":"integer","minimum":0,"default":0,"description":"Starting character offset."},
                "max_chars":{"type":"integer","minimum":1,"default":32768,"description":"Maximum characters returned."}
            }),
            vec!["url"],
        ),
        "monitor" => (
            "Run a background shell command and deliver stdout as session wake notifications.",
            json!({
                "description":{"type":"string","description":"Short purpose of this watch."},
                "command":{"type":"string","description":"Shell command to run in the session directory."},
                "timeout_ms":{"type":"integer","minimum":0,"default":300000,"description":"Lifetime in milliseconds; zero runs until stopped."},
                "persistent":{"type":"boolean","default":false,"description":"Run until stopped or session end, ignoring timeout_ms."}
            }),
            vec!["description", "command"],
        ),
        "monitor_stop" => (
            "Stop a monitor and its process group.",
            json!({"task_id":{"type":"string","description":"Monitor task identifier."}}),
            vec!["task_id"],
        ),
        "monitor_list" => ("List active monitors.", json!({}), vec![]),
        "cron_create" => (
            "Schedule a local-time prompt; recurring jobs expire after seven days.",
            json!({
                "cron":{"type":"string","description":"Five local-time fields: minute hour day-of-month month day-of-week."},
                "prompt":{"type":"string","description":"Prompt to deliver when the job fires."},
                "recurring":{"type":"boolean","default":true,"description":"Repeat after firing; false creates a one-shot job."}
            }),
            vec!["cron", "prompt"],
        ),
        "cron_list" => (
            "List cron jobs and their next local fire times.",
            json!({}),
            vec![],
        ),
        "cron_delete" => (
            "Delete a cron job.",
            json!({"id":{"type":"string","description":"Cron job identifier."}}),
            vec!["id"],
        ),
        "schedule_wakeup" => (
            "Replace the pending dynamic wakeup, or cancel it with stop; leaves cron jobs intact.",
            json!({
                "delay_seconds":{"type":"integer","description":"Delay clamped to 60..=3600 seconds; required unless stop is true."},
                "prompt":{"type":"string","description":"Wake prompt; required unless stop is true."},
                "reason":{"type":"string","description":"Reason for waking; required unless stop is true."},
                "stop":{"type":"boolean","default":false,"description":"Cancel the pending dynamic wakeup."},
                "noop":{"type":"boolean","default":false,"description":"Record whether the current loop check found no change to report (metadata only; the wakeup still fires)."}
            }),
            vec![],
        ),
        _ => unreachable!("capability registry returned unknown tool"),
    };
    let schema = json!({"type":"object","properties":properties,"required":required});
    let mut definition = json!({"name":name,"description":description,"inputSchema":schema});
    match name {
        "gh_subscribe" | "gh_unsubscribe" => {
            definition["annotations"] =
                json!({"readOnlyHint":false,"destructiveHint":false,"idempotentHint":true});
        }
        "gh_subscriptions" => definition["annotations"] = json!({"readOnlyHint":true}),
        _ => {}
    }
    definition
}

#[cfg(all(test, unix))]
mod tests {
    use super::*;
    use std::io::{BufRead, BufReader, Write};
    use std::os::unix::net::{UnixListener, UnixStream};
    use std::time::Duration;

    fn exchange(socket: &Path, harness: HarnessKind, method: &str, params: Value) -> Value {
        exchange_with_github(socket, harness, false, method, params)
    }

    fn exchange_with_github(
        socket: &Path,
        harness: HarnessKind,
        github_subscribe: bool,
        method: &str,
        params: Value,
    ) -> Value {
        let (server, mut client) = UnixStream::pair().unwrap();
        client
            .set_read_timeout(Some(Duration::from_secs(5)))
            .unwrap();
        let socket = socket.to_path_buf();
        let thread = std::thread::spawn(move || {
            serve(
                &socket,
                harness,
                github_subscribe,
                BufReader::new(server.try_clone().unwrap()),
                server,
            )
            .unwrap()
        });
        serde_json::to_writer(
            &mut client,
            &json!({"jsonrpc":"2.0","id":1,"method":method,"params":params}),
        )
        .unwrap();
        client.write_all(b"\n").unwrap();
        let mut line = String::new();
        BufReader::new(client.try_clone().unwrap())
            .read_line(&mut line)
            .unwrap();
        client.shutdown(std::net::Shutdown::Write).unwrap();
        thread.join().unwrap();
        serde_json::from_str(&line).unwrap()
    }

    #[test]
    fn subscribe_advertisement_and_forwarding_follow_launch_gate() {
        let root = tempfile::tempdir().unwrap();
        let socket = root.path().join("util.sock");
        let listener = UnixListener::bind(&socket).unwrap();
        let disabled =
            exchange_with_github(&socket, HarnessKind::Claude, false, "tools/list", json!({}));
        assert!(disabled["result"]["tools"].as_array().unwrap().is_empty());
        for tool in ["gh_subscribe", "gh_unsubscribe", "gh_subscriptions"] {
            let rejected = exchange_with_github(
                &socket,
                HarnessKind::Claude,
                false,
                "tools/call",
                json!({"name":tool, "arguments":{"target":"#1", "subscription_id":"ghq-1"}}),
            );
            assert_eq!(rejected["result"]["isError"], true, "{tool}");
        }
        let enabled =
            exchange_with_github(&socket, HarnessKind::Claude, true, "tools/list", json!({}));
        let tools = enabled["result"]["tools"].as_array().unwrap();
        assert_eq!(
            tools
                .iter()
                .map(|tool| tool["name"].as_str().unwrap())
                .collect::<Vec<_>>(),
            ["gh_subscribe", "gh_unsubscribe", "gh_subscriptions"]
        );
        assert_eq!(
            tools[0]["annotations"],
            json!({"readOnlyHint":false,"destructiveHint":false,"idempotentHint":true})
        );
        // Either of target or query, so neither is required by the schema.
        assert_eq!(tools[0]["inputSchema"]["required"], json!([]));
        assert_eq!(
            tools[1]["inputSchema"]["required"],
            json!(["subscription_id"])
        );
        assert_eq!(tools[2]["annotations"], json!({"readOnlyHint":true}));
        let worker = std::thread::spawn(move || {
            let (mut stream, _) = listener.accept().unwrap();
            let mut line = String::new();
            BufReader::new(stream.try_clone().unwrap())
                .read_line(&mut line)
                .unwrap();
            let req: Value = serde_json::from_str(&line).unwrap();
            assert_eq!(req["tool"], "gh_subscribe");
            assert_eq!(req["arguments"]["target"], "#1");
            writeln!(stream, "{}", json!({"ok":true,"result":{"number":1}})).unwrap();
        });
        let reply = exchange_with_github(
            &socket,
            HarnessKind::Claude,
            true,
            "tools/call",
            json!({"name":"gh_subscribe", "arguments":{"target":"#1"}}),
        );
        assert_ne!(reply["result"]["isError"], true);
        worker.join().unwrap();
    }

    #[test]
    fn util_mcp_stdio_selectively_advertises_tools_and_instructions() {
        use HarnessKind::*;
        for (harness, expected) in [
            (
                Codex,
                vec![
                    "web_fetch",
                    "monitor",
                    "monitor_stop",
                    "monitor_list",
                    "cron_create",
                    "cron_list",
                    "cron_delete",
                    "schedule_wakeup",
                ],
            ),
            (
                Antigravity,
                vec!["web_fetch", "monitor", "monitor_stop", "monitor_list"],
            ),
            (
                Kimi,
                vec!["monitor", "monitor_stop", "monitor_list", "schedule_wakeup"],
            ),
            (Muse, vec!["schedule_wakeup"]),
            (Claude, vec![]),
            (
                OpenCode,
                vec![
                    "monitor",
                    "monitor_stop",
                    "monitor_list",
                    "cron_create",
                    "cron_list",
                    "cron_delete",
                    "schedule_wakeup",
                ],
            ),
            (
                Dsh,
                vec![
                    "monitor",
                    "monitor_stop",
                    "monitor_list",
                    "cron_create",
                    "cron_list",
                    "cron_delete",
                    "schedule_wakeup",
                ],
            ),
            (
                Grok,
                vec![
                    "monitor",
                    "monitor_stop",
                    "monitor_list",
                    "cron_create",
                    "cron_list",
                    "cron_delete",
                    "schedule_wakeup",
                ],
            ),
        ] {
            let reply = exchange(Path::new("/missing.sock"), harness, "tools/list", json!({}));
            let actual: Vec<_> = reply["result"]["tools"]
                .as_array()
                .unwrap()
                .iter()
                .map(|tool| tool["name"].as_str().unwrap())
                .collect();
            assert_eq!(actual, expected);
            let init = exchange(
                Path::new("/missing.sock"),
                harness,
                "initialize",
                json!({"protocolVersion":"2025-03-26"}),
            );
            assert_eq!(init["result"]["serverInfo"]["name"], "mj-util");
            assert_eq!(init["result"]["protocolVersion"], "2025-03-26");
            let instructions = init["result"]["instructions"].as_str().unwrap();
            for name in ["web_fetch", "monitor", "cron_create", "schedule_wakeup"] {
                assert_eq!(instructions.contains(name), expected.contains(&name));
            }
        }
    }

    #[test]
    fn util_mcp_stdio_round_trips_worker_results_and_refuses_disabled_tools() {
        let root = tempfile::tempdir().unwrap();
        let socket = root.path().join("claude.sock");
        let listener = UnixListener::bind(&socket).unwrap();
        for (harness, name) in [
            (HarnessKind::Kimi, "web_fetch"),
            (HarnessKind::Antigravity, "cron_create"),
        ] {
            let reply = exchange(
                &socket,
                harness,
                "tools/call",
                json!({"name":name,"arguments":{}}),
            );
            assert_eq!(reply["result"]["isError"], true);
            assert!(
                reply["result"]["content"][0]["text"]
                    .as_str()
                    .unwrap()
                    .contains("not enabled")
            );
            listener.set_nonblocking(true).unwrap();
            assert_eq!(
                listener.accept().unwrap_err().kind(),
                io::ErrorKind::WouldBlock
            );
            listener.set_nonblocking(false).unwrap();
        }
        let worker = std::thread::spawn(move || {
            for ok in [true, false] {
                let (mut stream, _) = listener.accept().unwrap();
                stream
                    .set_read_timeout(Some(Duration::from_secs(5)))
                    .unwrap();
                let mut line = String::new();
                BufReader::new(stream.try_clone().unwrap())
                    .read_line(&mut line)
                    .unwrap();
                let request: UtilMcpRpcRequest = serde_json::from_str(&line).unwrap();
                assert_eq!(request.tool, "web_fetch");
                assert_eq!(request.arguments, json!({"url":"https://example.com"}));
                let response = UtilMcpRpcResponse {
                    ok,
                    result: ok.then(|| json!({"content":"x".repeat(128*1024)})),
                    error: (!ok).then(|| "fetch failed".into()),
                };
                serde_json::to_writer(&mut stream, &response).unwrap();
                stream.write_all(b"\n").unwrap();
            }
        });
        for ok in [true, false] {
            let reply = exchange(
                &socket,
                HarnessKind::Codex,
                "tools/call",
                json!({"name":"web_fetch","arguments":{"url":"https://example.com"}}),
            );
            assert_eq!(reply["result"]["isError"], !ok);
            let text = reply["result"]["content"][0]["text"].as_str().unwrap();
            let content: Value = serde_json::from_str(text).unwrap();
            if ok {
                assert_eq!(content["content"].as_str().unwrap().len(), 128 * 1024);
            } else {
                assert_eq!(content["error"], "fetch failed");
            }
        }
        worker.join().unwrap();
    }
}
