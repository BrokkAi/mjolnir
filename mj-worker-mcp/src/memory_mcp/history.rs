//! History tools and their connection-only worker transport.
use anyhow::{Context, Result, bail};
use mj_core::history::HistoryQuery;
use serde_json::{Value, json};
use std::io::{BufRead, Read};
use std::path::PathBuf;
use std::sync::Arc;
#[cfg(unix)]
use std::sync::Mutex;
use std::sync::atomic::{AtomicBool, Ordering};

#[derive(Clone)]
pub(super) struct Client {
    socket: Option<PathBuf>,
    stopped: Arc<AtomicBool>,
    #[cfg(unix)]
    streams: Arc<Mutex<std::collections::BTreeMap<String, std::os::unix::net::UnixStream>>>,
}

impl Client {
    pub fn new(socket: Option<PathBuf>) -> Self {
        Self {
            socket,
            stopped: Arc::new(AtomicBool::new(false)),
            #[cfg(unix)]
            streams: Default::default(),
        }
    }
    pub fn enabled(&self) -> bool {
        self.socket.is_some()
    }
    fn stop(&self) {
        self.stopped.store(true, Ordering::Release);
        #[cfg(unix)]
        for stream in self
            .streams
            .lock()
            .expect("history connection lock poisoned")
            .values()
        {
            if let Err(error) = stream.shutdown(std::net::Shutdown::Both) {
                tracing::debug!(%error, "closing history connection");
            }
        }
    }

    pub fn call(&self, params: &Value) -> Result<(Value, bool)> {
        let name = params
            .get("name")
            .and_then(Value::as_str)
            .context("missing history tool name")?;
        let query: HistoryQuery = serde_json::from_value(
            json!({"tool":name,"arguments":params.get("arguments").cloned().unwrap_or_else(|| json!({}))}),
        )?;
        query.validate()?;
        match self.send(query) {
            Ok(result) => {
                // The worker answers a daemon-outage refusal with the
                // structured payload in a successful history result. It is
                // still a tool error, and every caller must see it as one.
                let daemon_unavailable = result.value.get("status").and_then(Value::as_str)
                    == Some(mj_core::history::DAEMON_UNAVAILABLE_STATUS);
                Ok((result.value, result.is_error || daemon_unavailable))
            }
            Err(error) => Ok((json!({"error":format!("{error:#}")}), true)),
        }
    }

    #[cfg(unix)]
    fn send(&self, query: HistoryQuery) -> Result<mj_core::history::HistoryResult> {
        use mj_core::relay::*;
        use std::io::Write;
        let path = self
            .socket
            .as_ref()
            .context("history tools are unavailable; resume with a current controller")?;
        let id = mj_core::state::new_session_id()?;
        let mut stream = mj_core::local_sockets::connect_unix_stream(path)?;
        stream.set_read_timeout(Some(
            mj_core::history::QUERY_TIMEOUT + std::time::Duration::from_secs(2),
        ))?;
        stream.set_write_timeout(Some(std::time::Duration::from_secs(5)))?;
        {
            let mut streams = self
                .streams
                .lock()
                .expect("history connection lock poisoned");
            anyhow::ensure!(
                !self.stopped.load(Ordering::Acquire),
                "memory MCP server is stopping"
            );
            anyhow::ensure!(
                streams.len() < mj_core::history::MAX_PENDING,
                "too many concurrent history queries"
            );
            streams.insert(id.clone(), stream.try_clone()?);
        }
        struct Remove(Client, String);
        impl Drop for Remove {
            fn drop(&mut self) {
                self.0
                    .streams
                    .lock()
                    .expect("history connection lock poisoned")
                    .remove(&self.1);
            }
        }
        let _remove = Remove(self.clone(), id.clone());
        let envelope = RelayRequestEnvelope {
            request_id: id.clone(),
            protocol_version: RELAY_PROTOCOL_VERSION,
            request: RelayRequest::HistoryQuery { query },
        };
        serde_json::to_writer(&mut stream, &envelope)?;
        stream.write_all(b"\n")?;
        let mut reader = std::io::BufReader::new(stream);
        let mut line = Vec::new();
        let (read, complete) = read_bounded_line(
            &mut reader,
            &mut line,
            mj_core::history::MAX_RESPONSE_BYTES + 4096,
        )?;
        anyhow::ensure!(read > 0, "worker closed the history connection");
        anyhow::ensure!(complete, "worker returned an incomplete history frame");
        let response: RelayResponseEnvelope = serde_json::from_slice(&line)?;
        anyhow::ensure!(response.request_id == id, "history reply identity mismatch");
        match response.body {
            RelayResponseBody::Ok {
                payload: RelayResponsePayload::HistoryResult { result },
            } => Ok(result),
            other => bail!("worker refused history query: {other:?}"),
        }
    }

    #[cfg(not(unix))]
    fn send(&self, _query: HistoryQuery) -> Result<mj_core::history::HistoryResult> {
        bail!("history forwarding requires a supported worker socket")
    }
}

/// End remote calls before the shared MCP server joins its call threads.
pub(super) struct ShutdownReader<R> {
    reader: R,
    client: Client,
}
impl<R> ShutdownReader<R> {
    pub fn new(reader: R, client: Client) -> Self {
        Self { reader, client }
    }
}
impl<R> Drop for ShutdownReader<R> {
    fn drop(&mut self) {
        self.client.stop();
    }
}
impl<R: Read> Read for ShutdownReader<R> {
    fn read(&mut self, bytes: &mut [u8]) -> std::io::Result<usize> {
        let n = self.reader.read(bytes)?;
        if n == 0 {
            self.client.stop();
        }
        Ok(n)
    }
}
impl<R: BufRead> BufRead for ShutdownReader<R> {
    fn fill_buf(&mut self) -> std::io::Result<&[u8]> {
        let bytes = self.reader.fill_buf()?;
        if bytes.is_empty() {
            self.client.stop();
        }
        Ok(bytes)
    }
    fn consume(&mut self, amount: usize) {
        self.reader.consume(amount);
    }
}

/// Advertise `search_history` and `read_session`. `get_session_brief`,
/// `search_sessions`, and `search_session` still dispatch through
/// [`Client::call`] for resumed transcripts and older workers; retire their
/// variants and handlers once
/// `RELAY_MIN_PROTOCOL_VERSION >= RELAY_READ_SESSION_V2_PROTOCOL`.
pub(super) fn tool_definitions() -> Vec<Value> {
    let page = json!({"type":"integer","minimum":1,"maximum":100,"default":20});
    let chars = json!({"type":"integer","minimum":1,"maximum":64000,"default":16000});
    let id = json!({"type":"string","description":"A session ID, a unique prefix of one, a native session UUID, or \"self\" for the calling session."});
    let index = json!({"type":"integer","minimum":0,"default":0});
    let tool = |name: &str, description: &str, properties: Value, required: Vec<&str>| {
        json!({"name":name,"description":description,
        "annotations":{"readOnlyHint":true,"destructiveHint":false},
        "inputSchema":{"type":"object","properties":properties,"required":required,"additionalProperties":false}})
    };
    let search_history = tool(
        "search_history",
        "Full-text search of earlier coding sessions, across all of them or within chosen ones. \
Matching is SQLite FTS5 with the `porter unicode61` tokenizer, case-insensitive, never regular expressions. \
Supported: Porter word stemming (`inventory` finds `inventories`, `retry` finds `retries`); whitespace-separated terms, all of which must match (AND); \
\"quoted phrases\" matching adjacent tokens in order (still Porter-stemmed, not literal byte-exact: \"retry inventory\" can match \"retries inventories\"); `OR` or `|` between alternatives, which bind tighter than AND (`1591 OR 1589 mbx` means `(1591 OR 1589) AND mbx`); \
and an explicit trailing `*` for prefixes (`a25b06ab*`, `5992*`, `diff-scop*`), which is how to find a short SHA, a session ID prefix, or a partial word. \
Not supported: regular expressions, and leading or mid-word wildcards (`*foo`, `foo*bar`). \
Scope: omit session_ids to search all indexed top-level sessions newest first, excluding the calling session (reported as self_hits_omitted). \
A global search returns one hit per session first, up to limit, then up to 3 per session, and pages on session boundaries with next_cursor. \
Pass session_ids (1 to 50 session IDs, unique prefixes, native UUIDs, or \"self\") for an uncapped search inside those sessions only. \
Sub-agent transcripts are not indexed; they appear in unresolved_sessions with parent_session_id and report_dir. \
Every hit carries i (message index), excerpt_offset, next_offset (when the excerpt was cut), text_chars, and hits_in_session. \
To expand a hit, call read_session(session_id, start=max(0, i-2), limit=6), or read_session(session_id, start=i, offset=next_offset) to continue a cut message, \
or repeat search_history with session_ids=[session_id] for every match in that session. \
With zero hits, term_counts lists the matches per term, and prefix_hits shows how many a trailing `*` would add. \
Indexed snapshots can lag live sessions and may omit timestamps or older tool output.",
        json!({
            "query":{"type":"string","description":"Terms, \"phrases\", `a OR b` alternatives, and `prefix*` terms. Not a regular expression."},
            "session_ids":{"type":"array","items":{"type":"string"},"maxItems":50,"description":"Search only these sessions: session IDs, unique prefixes, native UUIDs, or \"self\" for the calling session. Omit to search all sessions."},
            "role":{"type":"string","enum":["user","assistant","tool","dialogue"],"description":"Match only messages from this role. \"dialogue\" matches user and assistant messages, not tool summaries."},
            "order":{"type":"string","enum":["newest","oldest"],"default":"newest","description":"Order sessions and within-session messages newest or oldest first."},
            "limit":{"type":"integer","minimum":1,"maximum":50,"default":20,"description":"Hits per page. Context messages do not count."},
            "context_messages":{"type":"integer","minimum":0,"maximum":5,"default":0,"description":"Adjacent messages to return before and after each hit."},
            "max_chars":{"type":"integer","minimum":1,"maximum":64000,"default":16000,"description":"Character budget for the page. A page returns fewer hits plus next_cursor rather than exceed it."},
            "cursor":{"type":"string","description":"next_cursor from the previous page of the same query, role, and scope."}
        }),
        vec!["query"],
    );
    vec![
        search_history,
        tool(
            "read_session",
            "Read a bounded page of an indexed session transcript. The reply names the session (title, tool, project, started, ended, total_messages) and each message carries i, role, text, offset, text_chars, and next_offset when cut. \
session_id accepts a session ID, a unique prefix, a native session UUID, or \"self\" for the calling session (a sub-agent gets its parent session ID and report_dir instead). \
Forward: start=max(0, i-2), limit=6 expands a search_history hit; follow next (start, offset) to continue inside a long message. \
Backward: tail=true reads the last page in chronological order; before=i reads the page ending before message i, and earlier.before gives the next such cursor. \
Drop tail and before (and pass limit=1) when following next after a cut backward message. tail and before cannot be combined with start or offset. \
role=\"user\" gives an outline of prompts (sub-agent reports can arrive as user messages); \"assistant\"; \"dialogue\" gives user and assistant turns without tool summaries; \"tool\" gives compact tool summaries, including peer send_message calls. \
max_message_chars=N skims: it shows at most N characters of each message, pages on whole messages, and 0 means no cap. \
Indexed snapshots can lag live sessions and may omit timestamps or older tool output. Cite session ID and message indices.",
            json!({
                "session_id":id,
                "start":index,
                "offset":index,
                "tail":{"type":"boolean","default":false,"description":"Read the final page, chronologically. Not with start or offset."},
                "before":{"type":"integer","minimum":0,"description":"Read the page that ends before this message index (exclusive). Not with start or offset."},
                "role":{"type":"string","enum":["user","assistant","tool","dialogue"],"description":"Only messages from this role; \"dialogue\" is user plus assistant."},
                "limit":page,
                "max_chars":chars,
                "max_message_chars":{"type":"integer","minimum":0,"maximum":64000,"description":"Show at most this many characters of each message; 0 means no cap."}
            }),
            vec!["session_id"],
        ),
    ]
}

#[cfg(all(test, unix))]
mod tests {
    use super::*;
    use std::io::{BufRead, BufReader, Write};
    use std::os::unix::net::UnixListener;

    /// A worker that has been silent past the daemon-presence grace answers a
    /// history query with a structured refusal. `mj-memory` must render that
    /// as the same `daemon_unavailable` shape and as a tool error.
    #[test]
    fn a_daemon_unavailable_history_result_renders_as_a_tool_error() {
        let directory = tempfile::tempdir().unwrap();
        let socket = directory.path().join("control.sock");
        let listener = UnixListener::bind(&socket).unwrap();
        let unavailable = mj_core::history::HistoryDaemonUnavailable::new("search_history", 45);
        let worker = std::thread::spawn(move || {
            let (stream, _) = listener.accept().unwrap();
            let mut reader = BufReader::new(stream);
            let mut line = String::new();
            reader.read_line(&mut line).unwrap();
            let request: mj_core::relay::RelayRequestEnvelope =
                serde_json::from_str(&line).unwrap();
            let response = mj_core::relay::RelayResponseEnvelope {
                request_id: request.request_id.clone(),
                protocol_version: request.protocol_version,
                body: mj_core::relay::RelayResponseBody::Ok {
                    payload: mj_core::relay::RelayResponsePayload::HistoryResult {
                        result: unavailable.result(request.request_id),
                    },
                },
            };
            let mut stream = reader.into_inner();
            let mut body = serde_json::to_vec(&response).unwrap();
            body.push(b'\n');
            stream.write_all(&body).unwrap();
        });
        let client = Client::new(Some(socket));
        let (value, is_error) = client
            .call(&json!({"name": "search_history", "arguments": {"query": "needle"}}))
            .unwrap();
        worker.join().unwrap();
        assert!(is_error, "{value}");
        assert_eq!(value["status"], "daemon_unavailable");
        assert_eq!(value["accepted"], false);
        assert_eq!(value["tool"], "search_history");
        assert_eq!(value["daemon_disconnected_seconds"], 45);
        assert_eq!(value["will_notify_on_return"], true);
        assert!(
            value["error"]
                .as_str()
                .unwrap()
                .contains("not collecting this session's requests"),
            "{value}"
        );
    }
}
