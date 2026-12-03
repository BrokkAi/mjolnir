//! Transcript projection and presentation implementation.

use agent_client_protocol::v1::schema::{
    SessionUpdate, ToolCall, ToolCallContent, ToolCallLocation, ToolCallStatus,
    ToolCallUpdateFields, ToolKind,
};
use mj_core::acp::RuntimeEvent;
use mj_core::packed_text::PackedText;
pub use mj_core::transcript::*;
use serde::Deserialize;
use serde_json::Value;
use tree_sitter::{Node, Parser};
const TOOL_SUMMARY_SOURCE_BYTES: usize = 64 * 1024;
const TOOL_SUMMARY_MAX_NESTING: usize = 16;
/// Stands for a command whose name is an expansion, such as `$E cargo test`.
const UNNAMED_COMMAND_SUMMARY: &str = "…";
/// Parser-rule version stored with cached tool summaries.
pub const TOOL_SUMMARY_VERSION: u8 = 14;

const ERROR_LINE_BYTES: usize = 256;
const EDIT_SNIPPET_BYTES: usize = 512;

fn truncate_utf8(text: &str, max_bytes: usize) -> &str {
    &text[..text.floor_char_boundary(max_bytes)]
}

fn first_error_line(output: &str, is_error: bool) -> Option<String> {
    if !is_error {
        return None;
    }
    output
        .lines()
        .map(str::trim)
        .find(|line| !line.is_empty())
        .map(|line| truncate_utf8(line, ERROR_LINE_BYTES).to_owned())
}

pub fn tool_output(call: &ToolCall, terminal_outputs: &[TerminalOutputRecord]) -> String {
    tool_content_details(
        &call.content,
        terminal_outputs,
        call.raw_output.as_ref(),
        tool_status(&call.status),
    )
    .join("\n")
}

pub fn tool_output_is_error(call: &ToolCall, terminal_outputs: &[TerminalOutputRecord]) -> bool {
    let mut outcome = crate::summary::ToolOutcome::from_raw_output(call.raw_output.as_ref());
    for record in terminal_outputs {
        outcome.observe_terminal(record.exit_code, record.signal.as_deref());
    }
    call.status == ToolCallStatus::Failed || outcome.is_error()
}

/// Capture compact output and edit evidence after all parts of a tool event
/// have been applied, including a terminal arriving after ACP settlement.
pub(crate) fn enrich_settled_tool(body: &mut TranscriptBody) {
    let TranscriptBody::Tool {
        call,
        terminal_outputs,
        presentation,
        ..
    } = body
    else {
        return;
    };
    if !matches!(
        call.typed_status(),
        ToolCallStatus::Completed | ToolCallStatus::Failed
    ) || presentation.as_ref().is_some_and(|p| p.detail_trimmed)
    {
        return;
    }
    let call = match call.decode() {
        Ok(call) => call,
        Err(error) => {
            tracing::warn!(%error, "could not enrich a stored tool call");
            return;
        }
    };
    let presentation = presentation.get_or_insert_with(|| Box::new(tool_call_presentation(&call)));
    let output = tool_output(&call, terminal_outputs);
    let is_error = tool_output_is_error(&call, terminal_outputs);
    presentation.output_line_count = Some(output.lines().count() as u64);
    presentation.output_is_error = Some(is_error);
    presentation.first_error_line = first_error_line(&output, is_error);
    presentation.edit_snippets.clear();
    if call.status == ToolCallStatus::Completed {
        for item in &call.content {
            if let ToolCallContent::Diff(diff) = item {
                let path = diff.path.to_string_lossy().replace('\\', "/");
                let patch = mj_core::diff::patch_of(diff);
                if !path.is_empty() && !patch.text.is_empty() {
                    presentation.edit_snippets.push(ToolEditSnippet {
                        path,
                        kind: if patch.created {
                            ToolEditKind::Write
                        } else {
                            ToolEditKind::Edit
                        },
                        snippet: truncate_utf8(&patch.text, EDIT_SNIPPET_BYTES).to_owned(),
                    });
                }
            }
        }
    }
    presentation.source = PackedText::default();
}

/// Keep the visible tool summary and the identities needed to attach a late
/// terminal result. The caller is responsible for persisting the full body.
///
/// Returns whether anything changed, so a caller can skip the write.
pub fn compact_tool_call_for_retention(body: &mut TranscriptBody) -> bool {
    let TranscriptBody::Tool {
        call, presentation, ..
    } = body
    else {
        return false;
    };
    if !matches!(
        call.typed_status(),
        ToolCallStatus::Completed | ToolCallStatus::Failed
    ) || presentation.as_ref().is_some_and(|p| p.detail_trimmed)
    {
        return false;
    }
    if !presentation
        .as_ref()
        .is_some_and(|p| p.output_line_count.is_some() && p.output_is_error.is_some())
    {
        enrich_settled_tool(body);
    }
    let TranscriptBody::Tool {
        call,
        terminal_outputs,
        terminal_refs,
        presentation: Some(presentation),
    } = body
    else {
        return false;
    };
    presentation.source = PackedText::default();
    presentation.detail_trimmed = true;
    for id in call
        .terminal_ids()
        .iter()
        .chain(terminal_outputs.iter().map(|record| &record.terminal_id))
    {
        if !terminal_refs.contains(id) {
            terminal_refs.push(id.clone());
        }
    }
    terminal_outputs.clear();
    call.edit(|value| {
        let Some(object) = value.as_object_mut() else {
            return;
        };
        for field in ["rawInput", "rawOutput", "_meta"] {
            object.remove(field);
        }
        let Some(content) = object
            .get_mut("content")
            .and_then(|value| value.as_array_mut())
        else {
            return;
        };
        // Diffs stay, because the transcript still shows their stat. Their patch
        // text does not, and neither do the two file copies an older record holds
        // instead of a patch: `diff::drop_patch_text` turns those into the
        // counts `format_diffstat` reads before dropping them.
        content.retain(|item| item.get("type").and_then(|kind| kind.as_str()) == Some("diff"));
        for item in content.iter_mut() {
            drop_diff_body(item);
        }
    });
    true
}

pub fn compact_transcript_body_for_retention(body: &mut TranscriptBody) -> bool {
    if let TranscriptBody::TerminalOutput {
        record,
        output_line_count,
        first_error_line: error_line,
        detail_trimmed,
    } = body
    {
        if *detail_trimmed {
            return false;
        }
        let output = record.output.text();
        *output_line_count = Some(output.lines().count() as u64);
        *error_line = first_error_line(
            &output,
            record.signal.is_some() || record.exit_code.is_some_and(|code| code != 0),
        );
        record.output = PackedText::default();
        *detail_trimmed = true;
        return true;
    }
    compact_tool_call_for_retention(body)
}

fn drop_diff_body(item: &mut serde_json::Value) {
    // Round-trip through `ToolCallContent`, not `Diff`: the variant tag lives
    // on the enum, and writing back a bare `Diff` would strip it and make the
    // whole tool call unreadable.
    let mut content = match serde_json::from_value::<ToolCallContent>(item.clone()) {
        Ok(content) => content,
        // Content this cannot read is content it must not rewrite.
        Err(error) => {
            tracing::warn!(%error, "skipping unreadable tool content during retention");
            return;
        }
    };
    let ToolCallContent::Diff(diff) = &mut content else {
        return;
    };
    if !mj_core::diff::drop_patch_text(diff) {
        return;
    }
    match serde_json::to_value(&content) {
        Ok(value) => *item = value,
        Err(error) => {
            tracing::warn!(%error, "could not rewrite a diff during retention");
        }
    }
}

#[derive(Debug, Clone, PartialEq, Eq)]
enum ToolSummarySource {
    Shell(String),
    Argv {
        executable: String,
        arguments: Vec<String>,
    },
}

/// Whether a partial update changes inputs used to derive the tool summary.
pub fn tool_call_update_changes_presentation(
    call: &ToolCall,
    fields: &ToolCallUpdateFields,
) -> bool {
    fields
        .title
        .as_ref()
        .is_some_and(|title| title != &call.title)
        || fields.kind.is_some_and(|kind| kind != call.kind)
        || fields
            .raw_input
            .as_ref()
            .is_some_and(|input| Some(input) != call.raw_input.as_ref())
        || (call.kind == ToolKind::Execute
            && fields
                .raw_output
                .as_ref()
                .is_some_and(|output| Some(output) != call.raw_output.as_ref())
            && command_source(call.raw_input.as_ref()).is_none())
}

/// Compute the stable presentation metadata for one complete ACP call.
pub fn tool_call_presentation(call: &ToolCall) -> ToolCallPresentation {
    let kind = call.kind;
    if kind == ToolKind::Execute {
        if let Some(source) = command_source(call.raw_input.as_ref()) {
            return presentation_from_source(
                source,
                ToolSummarySourceKind::RawInput,
                kind,
                &call.title,
            );
        }
        if let Some(source) = command_source(call.raw_output.as_ref()) {
            return presentation_from_source(
                source,
                ToolSummarySourceKind::RawOutput,
                kind,
                &call.title,
            );
        }
    }
    presentation_from_title(&call.title, kind)
}

/// Use cached presentation data when it was produced by current parser rules,
/// otherwise rebuild it from the complete stored call. This lets parser fixes
/// repair existing transcripts while current summaries remain cheap to load.
///
/// Retention drops a finished call's raw input and output, so a summary made
/// from them is kept: rebuilt from what remains, it could only get worse.
pub fn materialized_tool_call_presentation(
    stored: Option<&ToolCallPresentation>,
    call: &ToolCall,
) -> ToolCallPresentation {
    match stored {
        Some(presentation)
            if presentation.summary_version >= TOOL_SUMMARY_VERSION
                || presentation.detail_trimmed
                || match presentation.source_kind {
                    ToolSummarySourceKind::RawInput => call.raw_input.is_none(),
                    ToolSummarySourceKind::RawOutput => call.raw_output.is_none(),
                    ToolSummarySourceKind::Title => false,
                } =>
        {
            presentation.clone()
        }
        Some(presentation) => {
            let mut rebuilt = tool_call_presentation(call);
            if presentation.output_line_count.is_some() {
                rebuilt.source = PackedText::default();
            }
            ToolCallPresentation {
                summary: rebuilt.summary,
                source: rebuilt.source,
                source_kind: rebuilt.source_kind,
                tool_kind: rebuilt.tool_kind,
                summary_version: rebuilt.summary_version,
                ..presentation.clone()
            }
        }
        None => tool_call_presentation(call),
    }
}

/// Apply the presentation-relevant portion of a partial ACP update to cached
/// metadata. ACP updates replace only fields that are present, so a title
/// update must not erase a summary selected from an earlier raw command.
pub fn update_tool_call_presentation(
    previous: Option<&ToolCallPresentation>,
    title: &str,
    kind: Option<ToolKind>,
    raw_input: Option<&Value>,
    raw_output: Option<&Value>,
) -> ToolCallPresentation {
    let next_kind = kind.unwrap_or_else(|| {
        previous
            .map(|presentation| presentation.tool_kind)
            .unwrap_or_default()
    });

    if next_kind == ToolKind::Execute {
        if let Some(source) = raw_input.and_then(|value| command_source(Some(value))) {
            return presentation_from_source(
                source,
                ToolSummarySourceKind::RawInput,
                next_kind,
                title,
            );
        }
        if let Some(source) = raw_output.and_then(|value| command_source(Some(value)))
            && (raw_input.is_some()
                || !previous.is_some_and(|previous| {
                    previous.source_kind == ToolSummarySourceKind::RawInput
                }))
        {
            return presentation_from_source(
                source,
                ToolSummarySourceKind::RawOutput,
                next_kind,
                title,
            );
        }
        if let Some(previous) = previous
            && previous.tool_kind == ToolKind::Execute
            && ((raw_input.is_none() && previous.source_kind == ToolSummarySourceKind::RawInput)
                || (raw_input.is_none()
                    && raw_output.is_none()
                    && previous.source_kind == ToolSummarySourceKind::RawOutput))
        {
            return ToolCallPresentation {
                tool_kind: next_kind,
                ..previous.clone()
            };
        }
    }

    presentation_from_title(title, next_kind)
}

fn command_source(raw: Option<&Value>) -> Option<ToolSummarySource> {
    let command = raw?.get("command")?;
    match command {
        Value::String(command) if !command.trim().is_empty() => {
            Some(ToolSummarySource::Shell(command.clone()))
        }
        Value::Array(argv) => {
            let argv = argv.iter().map(Value::as_str).collect::<Option<Vec<_>>>()?;
            let first = argv.first()?.trim();
            if first.is_empty() {
                return None;
            }
            if is_shell_interpreter(first)
                && let Some(script) = shell_script_argument(&argv[1..])
            {
                return Some(ToolSummarySource::Shell(script.to_owned()));
            }
            Some(ToolSummarySource::Argv {
                executable: first.to_owned(),
                arguments: argv[1..]
                    .iter()
                    .map(|argument| (*argument).to_owned())
                    .collect(),
            })
        }
        _ => None,
    }
}

fn executable_basename(executable: &str) -> &str {
    if executable.contains('/') {
        let trimmed = executable.trim_end_matches('/');
        return trimmed
            .rsplit('/')
            .next()
            .filter(|name| !name.is_empty())
            .unwrap_or(executable);
    }
    let has_windows_separator = executable
        .as_bytes()
        .windows(2)
        .any(|pair| pair[0] == b'\\' && !pair[1].is_ascii_whitespace());
    if has_windows_separator {
        let trimmed = executable.trim_end_matches('\\');
        return trimmed
            .rsplit('\\')
            .next()
            .filter(|name| !name.is_empty())
            .unwrap_or(executable);
    }
    executable
}

fn is_shell_interpreter_name(basename: &str) -> bool {
    matches!(basename, "sh" | "bash" | "dash" | "zsh")
}

fn is_shell_interpreter(value: &str) -> bool {
    is_shell_interpreter_name(executable_basename(value))
}

fn shell_script_argument<'a>(arguments: &'a [&'a str]) -> Option<&'a str> {
    arguments.get(shell_script_index(arguments)?).copied()
}

/// Where the script a shell runs with `-c` is among its arguments.
fn shell_script_index(arguments: &[&str]) -> Option<usize> {
    for (index, argument) in arguments.iter().enumerate() {
        if *argument == "--" {
            return None;
        }
        if *argument == "-c"
            || *argument == "--command"
            || (argument.starts_with('-')
                && !argument.starts_with("--")
                && argument[1..].contains('c'))
        {
            return (index + 1 < arguments.len()).then_some(index + 1);
        }
    }
    None
}

/// The script of a command that is nothing but a shell running one `-c`
/// script, such as `/bin/bash -lc "python3 x.py"`. Codex reports some commands
/// with the shell it wraps every command in, as one string. The wrapper says
/// no more there than it does in an argv call, which drops it the same way.
fn wrapped_shell_script(command: &str) -> Option<String> {
    let mut parser = Parser::new();
    parser
        .set_language(&tree_sitter_bash::LANGUAGE.into())
        .ok()?;
    let tree = parser.parse(command, None)?;
    let root = tree.root_node();
    if root.has_error() || root.named_child_count() != 1 {
        return None;
    }
    let node = root.named_child(0)?;
    if node.kind() != "command" {
        return None;
    }
    let name = shell_command_name(node.child_by_field_name("name")?, command)?;
    let mut cursor = node.walk();
    let arguments = node
        .children_by_field_name("argument", &mut cursor)
        .collect::<Vec<_>>();
    // Only the name and its arguments: an environment assignment before the
    // shell is part of what the command does.
    if !is_shell_interpreter(&name) || node.named_child_count() != arguments.len() + 1 {
        return None;
    }
    let words = arguments
        .iter()
        .map(|argument| &command[argument.byte_range()])
        .collect::<Vec<_>>();
    shell_literal_text(arguments[shell_script_index(&words)?], command)
}

/// The text a shell passes on for a quoted or plain word. Codex quotes a
/// script holding both kinds of quote as several quoted pieces in a row, such
/// as `"rg '"'^fn'"' src"`, so a concatenation is the text of its pieces.
pub(crate) fn shell_literal_text(node: Node<'_>, source: &str) -> Option<String> {
    let text = &source[node.byte_range()];
    match node.kind() {
        "raw_string" => Some(text.strip_prefix('\'')?.strip_suffix('\'')?.to_owned()),
        "string" => Some(unescape_double_quoted(
            text.strip_prefix('"')?.strip_suffix('"')?,
        )),
        "word" => Some(unescape_word(text)),
        "concatenation" => {
            let mut cursor = node.walk();
            let mut end = node.start_byte();
            let mut joined = String::new();
            for piece in node.children(&mut cursor) {
                // Every byte must belong to a piece this reads.
                if piece.start_byte() != end {
                    return None;
                }
                end = piece.end_byte();
                joined.push_str(&shell_literal_text(piece, source)?);
            }
            (end == node.end_byte()).then_some(joined)
        }
        _ => None,
    }
}

/// The text of an unquoted word, where a backslash escapes any character and
/// a backslash before a newline joins the lines.
fn unescape_word(text: &str) -> String {
    let mut unescaped = String::with_capacity(text.len());
    let mut characters = text.chars();
    while let Some(character) = characters.next() {
        match character {
            '\\' => match characters.next() {
                Some('\n') | None => {}
                Some(escaped) => unescaped.push(escaped),
            },
            character => unescaped.push(character),
        }
    }
    unescaped
}

/// The text a shell reads from inside double quotes, where a backslash
/// escapes only `$`, a backquote, `"`, a backslash, and a newline.
fn unescape_double_quoted(text: &str) -> String {
    let mut unescaped = String::with_capacity(text.len());
    let mut characters = text.chars().peekable();
    while let Some(character) = characters.next() {
        if character == '\\' {
            match characters.peek() {
                Some('$' | '`' | '"' | '\\') => {
                    unescaped.extend(characters.next());
                    continue;
                }
                Some('\n') => {
                    characters.next();
                    continue;
                }
                _ => {}
            }
        }
        unescaped.push(character);
    }
    unescaped
}

fn presentation_from_source(
    source: ToolSummarySource,
    source_kind: ToolSummarySourceKind,
    tool_kind: ToolKind,
    title: &str,
) -> ToolCallPresentation {
    let (source, summary) = match source {
        ToolSummarySource::Shell(source) => {
            let bounded = bound_summary_source(&source);
            if let Some(script) = wrapped_shell_script(&bounded)
                && let Some(summary) = summarize_shell(&script, 1)
            {
                (script, summary)
            } else {
                let summary = summarize_shell(&bounded, 0)
                    .or_else(|| first_meaningful_token(title))
                    .unwrap_or_else(|| "tool".to_owned());
                (bounded, summary)
            }
        }
        ToolSummarySource::Argv {
            executable,
            arguments,
        } => {
            let source = std::iter::once(executable.as_str())
                .chain(arguments.iter().map(String::as_str))
                .collect::<Vec<_>>()
                .join(" ");
            let bounded = bound_summary_source(&source);
            let summary = summarize_invocation(&executable, &arguments)
                .or_else(|| first_meaningful_token(title))
                .unwrap_or_else(|| "tool".to_owned());
            (bounded, summary)
        }
    };
    ToolCallPresentation {
        summary,
        source: source.into(),
        source_kind,
        tool_kind,
        summary_version: TOOL_SUMMARY_VERSION,
        ..Default::default()
    }
}

fn presentation_from_title(title: &str, tool_kind: ToolKind) -> ToolCallPresentation {
    let source = title_source(title);
    let bounded = bound_summary_source(&source);
    let summary = if tool_kind == ToolKind::Execute {
        summarize_shell(&bounded, 0)
            .or_else(|| first_meaningful_token(&bounded))
            .unwrap_or_else(|| "tool".to_owned())
    } else if bounded.trim_end().ends_with('?') {
        // A question tool (Claude's AskUserQuestion) is titled with the
        // question; its first word alone ("Which") says nothing.
        bounded.trim().to_owned()
    } else {
        first_meaningful_token(&bounded).unwrap_or_else(|| "tool".to_owned())
    };
    ToolCallPresentation {
        summary,
        source: bounded.into(),
        source_kind: ToolSummarySourceKind::Title,
        tool_kind,
        summary_version: TOOL_SUMMARY_VERSION,
        ..Default::default()
    }
}

/// The short name shown for a call to one of Mjolnir's own MCP servers
/// (`mj-agents`, `mj-review`, `mj-memory`; Codex registers them as
/// `mj_agents` and so on): `mj_<tool>`. Harnesses title such a call
/// `mcp__<server>__<tool>`, `mcp:<server>/<tool>`, `mcp.<server>.<tool>`,
/// `<server>.<tool>`, or Antigravity's `Run mcp_<server>_<tool>` /
/// `mcp_<server>_<tool>`, sometimes followed by a bracketed status such as
/// ` [in_progress]`, which is kept. For any other tool titled `Run <tool>`
/// (a single tool-name token, optionally followed by a bracketed status),
/// the leading `Run ` prefix is stripped. Multi-word titles and other
/// strings are left alone. Stored titles and the logic that matches on them
/// keep the raw spelling.
pub fn tool_display_title(title: &str) -> std::borrow::Cow<'_, str> {
    let trimmed = title.trim();
    let (stripped_run, rest) = match trimmed.strip_prefix("Run ") {
        Some(after) => (true, after.trim_start()),
        None => (false, trimmed),
    };
    let (name, suffix) = match rest.split_once(' ') {
        Some((name, tail)) if is_bracketed_status_suffix(tail) => (name, &rest[name.len()..]),
        Some(_) => return title.into(),
        None => (rest, ""),
    };
    if stripped_run && !is_tool_name_token(name) {
        return title.into();
    }
    let tool = name
        .strip_prefix("mcp__")
        .and_then(|rest| rest.split_once("__"))
        .or_else(|| name.strip_prefix("mcp:").and_then(|r| r.split_once('/')))
        .or_else(|| name.strip_prefix("mcp.").and_then(|r| r.split_once('.')))
        .or_else(|| {
            name.strip_prefix("mcp_")
                .filter(|rest| rest.starts_with("mj-"))
                .and_then(|rest| rest.split_once('_'))
        })
        .or_else(|| name.split_once('.'))
        .filter(|(server, tool)| {
            (server.starts_with("mj-") || server.starts_with("mj_"))
                && !tool.is_empty()
                && tool.chars().all(|c| c.is_ascii_alphanumeric() || c == '_')
        })
        .map(|(_, tool)| tool);
    match tool {
        Some(tool) => format!("mj_{tool}{suffix}").into(),
        None if stripped_run => rest.into(),
        None => title.into(),
    }
}

fn is_bracketed_status_suffix(tail: &str) -> bool {
    tail.strip_prefix('[')
        .and_then(|inner| inner.strip_suffix(']'))
        .is_some_and(|inner| !inner.is_empty() && !inner.contains(['[', ']']))
}

fn is_tool_name_token(token: &str) -> bool {
    !token.is_empty()
        && token
            .chars()
            .all(|c| c.is_ascii_alphanumeric() || matches!(c, '_' | '-' | '.' | ':' | '/'))
}

fn title_source(title: &str) -> String {
    let title = title.trim();
    let display = tool_display_title(title);
    if display.as_ref() != title {
        return display.into_owned();
    }
    let title = title
        .strip_prefix("Running:")
        .or_else(|| title.strip_prefix("Starting background:"))
        .map(str::trim)
        .unwrap_or(title);
    if let Some(inner) = title
        .strip_prefix("Execute `")
        .and_then(|value| value.strip_suffix('`'))
    {
        return inner.to_owned();
    }
    title.to_owned()
}

fn first_meaningful_token(value: &str) -> Option<String> {
    let token = value
        .split_whitespace()
        .next()?
        .trim_matches(|character: char| {
            !character.is_alphanumeric() && character != '/' && character != '.' && character != '_'
        });
    if token.is_empty() {
        None
    } else {
        Some(token.trim_matches(['\'', '"', '`']).to_owned())
    }
}

fn bound_summary_source(source: &str) -> String {
    if source.len() <= TOOL_SUMMARY_SOURCE_BYTES {
        return source.to_owned();
    }
    let mut end = TOOL_SUMMARY_SOURCE_BYTES;
    while !source.is_char_boundary(end) {
        end -= 1;
    }
    source[..end].to_owned()
}

fn summarize_shell(source: &str, nesting: usize) -> Option<String> {
    // SSH chains need no quoting, so the byte bound alone cannot bound their
    // recursive parsing. Keep nested shell scripts within the same budget.
    if nesting >= TOOL_SUMMARY_MAX_NESTING {
        return Some("…".to_owned());
    }
    let mut parser = Parser::new();
    parser
        .set_language(&tree_sitter_bash::LANGUAGE.into())
        .ok()?;
    let tree = parser.parse(source, None)?;
    let root = tree.root_node();
    if root.has_error() {
        return None;
    }

    let mut commands = Vec::new();
    let mut operators = Vec::new();
    let mut subshells = Vec::new();
    if !collect_shell_tokens(
        root,
        source,
        nesting,
        &mut commands,
        &mut operators,
        &mut subshells,
    ) {
        return None;
    }
    // A script whose every command is named by an expansion says nothing the
    // tool's title does not.
    if commands
        .iter()
        .all(|command| command.summary == UNNAMED_COMMAND_SUMMARY)
    {
        return None;
    }
    commands.sort_by_key(|command| command.start);
    operators.sort_by_key(|operator| operator.start);
    subshells.sort_by_key(|subshell| subshell.start);

    let mut tokens = Vec::new();
    for (index, command) in commands.iter().enumerate() {
        if index > 0 {
            let previous = &commands[index - 1];
            let separator = shell_separator_between(previous, command, &operators);
            tokens.push(ShellToken {
                start: separator.start,
                text: separator.kind,
                order: 1,
            });
        }
        tokens.push(ShellToken {
            start: command.start,
            text: command.summary.clone(),
            order: 2,
        });
    }

    // Parentheses are meaningful only for subshells that contain a command we
    // retained. Other punctuation, such as case arms and group delimiters,
    // is structural and must not leak into the compact summary.
    for subshell in subshells {
        if !commands
            .iter()
            .any(|command| command.start >= subshell.start && command.end <= subshell.end)
        {
            continue;
        }
        let close = subshell.end.saturating_sub(1);
        tokens.push(ShellToken {
            start: subshell.start,
            text: "(".to_owned(),
            order: 0,
        });
        tokens.push(ShellToken {
            start: close,
            text: ")".to_owned(),
            order: 3,
        });
    }

    tokens.sort_by_key(|token| (token.start, token.order));
    Some(join_shell_tokens(
        tokens.into_iter().map(|token| token.text).collect(),
    ))
}

#[derive(Debug, Clone)]
struct ShellCommandToken {
    start: usize,
    end: usize,
    summary: String,
}

#[derive(Debug, Clone)]
struct ShellOperatorToken {
    start: usize,
    kind: String,
}

#[derive(Debug, Clone)]
struct ShellSubshell {
    start: usize,
    end: usize,
}

#[derive(Debug, Clone)]
struct ShellToken {
    start: usize,
    text: String,
    order: u8,
}

fn collect_shell_tokens(
    node: Node<'_>,
    source: &str,
    nesting: usize,
    commands: &mut Vec<ShellCommandToken>,
    operators: &mut Vec<ShellOperatorToken>,
    subshells: &mut Vec<ShellSubshell>,
) -> bool {
    let kind = node.kind();
    if matches!(kind, "command_substitution" | "process_substitution") {
        return true;
    }
    if kind == "command" {
        commands.push(ShellCommandToken {
            start: node.start_byte(),
            end: node.end_byte(),
            summary: summarize_command_node(node, source, nesting)
                .unwrap_or_else(|| UNNAMED_COMMAND_SUMMARY.to_owned()),
        });
        return true;
    }
    if kind == "variable_assignment" {
        return collect_assignment_substitutions(
            node, source, nesting, commands, operators, subshells,
        );
    }
    if is_shell_operator(node) {
        operators.push(ShellOperatorToken {
            start: node.start_byte(),
            kind: kind.to_owned(),
        });
        return true;
    }

    if kind == "subshell" {
        subshells.push(ShellSubshell {
            start: node.start_byte(),
            end: node.end_byte(),
        });
    }

    let mut cursor = node.walk();
    node.children(&mut cursor)
        .all(|child| collect_shell_tokens(child, source, nesting, commands, operators, subshells))
}

/// An assignment that is a statement of its own, such as
/// `T=$(git grep -l x)`, runs the commands substituted into its value.
/// An assignment before a command is part of that command and never gets here.
fn collect_assignment_substitutions(
    node: Node<'_>,
    source: &str,
    nesting: usize,
    commands: &mut Vec<ShellCommandToken>,
    operators: &mut Vec<ShellOperatorToken>,
    subshells: &mut Vec<ShellSubshell>,
) -> bool {
    let mut cursor = node.walk();
    node.children(&mut cursor).all(|child| {
        if child.kind() == "command_substitution" {
            let mut cursor = child.walk();
            child.children(&mut cursor).all(|grandchild| {
                collect_shell_tokens(grandchild, source, nesting, commands, operators, subshells)
            })
        } else {
            collect_assignment_substitutions(child, source, nesting, commands, operators, subshells)
        }
    })
}

fn shell_separator_between(
    previous: &ShellCommandToken,
    next: &ShellCommandToken,
    operators: &[ShellOperatorToken],
) -> ShellOperatorToken {
    let mut candidates = operators
        .iter()
        .filter(|operator| operator.start >= previous.end && operator.start < next.start);
    let structural = candidates.clone().find(|operator| operator.kind != ";");
    if let Some(operator) = structural {
        return operator.clone();
    }
    if let Some(operator) = candidates.find(|operator| operator.kind == ";") {
        return operator.clone();
    }
    ShellOperatorToken {
        start: previous.end,
        kind: ";".to_owned(),
    }
}

/// One argument of a parsed invocation. `value` is its text without matching
/// quotes; `literal` is false when the text contains an expansion, so `value`
/// is not what the program receives.
#[derive(Debug, Clone)]
struct InvocationArgument {
    value: String,
    literal: bool,
}

fn summarize_command_node(node: Node<'_>, source: &str, nesting: usize) -> Option<String> {
    let name = node.child_by_field_name("name")?;
    let executable = shell_command_name(name, source)?;
    let mut cursor = node.walk();
    let arguments = node
        .children_by_field_name("argument", &mut cursor)
        .map(|argument| match shell_argument_value(argument, source) {
            Some(value) => InvocationArgument {
                value,
                literal: true,
            },
            None => InvocationArgument {
                value: strip_matching_quotes(source[argument.byte_range()].trim()).to_owned(),
                literal: false,
            },
        })
        .collect::<Vec<_>>();
    summarize_invocation_with_literals(&executable, &arguments, nesting)
}

fn shell_command_name(node: Node<'_>, source: &str) -> Option<String> {
    if contains_dynamic_shell_node(node) {
        return None;
    }
    normalize_command_name(&source[node.byte_range()])
}

fn shell_argument_value(node: Node<'_>, source: &str) -> Option<String> {
    if contains_dynamic_shell_node(node) {
        return None;
    }
    let text = source[node.byte_range()].trim();
    if text.is_empty() {
        return None;
    }
    Some(strip_matching_quotes(text).to_owned())
}

fn contains_dynamic_shell_node(node: Node<'_>) -> bool {
    if matches!(
        node.kind(),
        "expansion"
            | "simple_expansion"
            | "command_substitution"
            | "process_substitution"
            | "arithmetic_expansion"
    ) {
        return true;
    }
    let mut cursor = node.walk();
    node.children(&mut cursor).any(contains_dynamic_shell_node)
}

fn summarize_invocation(executable: &str, arguments: &[String]) -> Option<String> {
    summarize_invocation_with_literals(
        executable,
        &arguments
            .iter()
            .map(|value| InvocationArgument {
                value: strip_matching_quotes(value).to_owned(),
                literal: true,
            })
            .collect::<Vec<_>>(),
        0,
    )
}

fn summarize_invocation_with_literals(
    executable: &str,
    arguments: &[InvocationArgument],
    nesting: usize,
) -> Option<String> {
    let mut executable = normalize_command_name(executable)?;
    let mut arguments = arguments;
    let mut words = Vec::new();
    // Reuse the invocation rules at each wrapper, consuming arguments rather
    // than growing the call stack for long chains of nested commands.
    'invocations: loop {
        let basename = executable_basename(&executable).to_owned();
        if is_shell_interpreter_name(&basename) {
            words.push(summarize_shell_invocation(&basename, arguments, nesting));
            break;
        }
        words.push(basename.clone());
        if !is_summary_executable(&basename) {
            break;
        }
        let mut index = 0;

        if matches!(basename.as_str(), "cargo" | "mbx")
            && arguments.first().is_some_and(|argument| {
                argument.literal && argument.value.starts_with('+') && argument.value.len() > 1
            })
        {
            index += 1;
        }

        let mut first_verb = loop {
            let Some(argument) = arguments.get(index) else {
                break 'invocations;
            };
            if !argument.literal {
                break 'invocations;
            }
            if argument.value == "--" || argument.value.starts_with('-') {
                if let Some(consumed) = known_option_arguments(&basename, None, arguments, index) {
                    index += consumed;
                    continue;
                }
                break 'invocations;
            }
            break argument.value.as_str();
        };

        if basename == "ssh" {
            words.push(first_verb.to_owned());
            index += 1;
            // OpenSSH also accepts options after the destination. The rest
            // is joined with spaces and interpreted by the remote shell.
            while let Some(argument) = arguments.get(index) {
                if !argument.literal || !argument.value.starts_with('-') {
                    break;
                }
                let Some(consumed) = known_option_arguments("ssh", None, arguments, index) else {
                    break 'invocations;
                };
                index += consumed;
                if argument.value == "--" {
                    break;
                }
            }
            let script = arguments[index..]
                .iter()
                .map(|argument| argument.value.as_str())
                .collect::<Vec<_>>()
                .join(" ");
            if !script.is_empty()
                && let Some(inner) = summarize_shell(&script, nesting + 1)
            {
                words.push(inner);
            }
            break;
        }

        if basename == "timeout" {
            let duration = first_verb
                .strip_suffix(['s', 'm', 'h', 'd'])
                .unwrap_or(first_verb);
            if duration.parse::<f64>().is_ok() {
                index += 1;
                let Some(argument) = arguments.get(index).filter(|argument| argument.literal)
                else {
                    break;
                };
                first_verb = &argument.value;
            }
        }

        if matches!(basename.as_str(), "nice" | "timeout") {
            let Some(inner) = normalize_command_name(first_verb) else {
                break;
            };
            executable = inner;
            arguments = &arguments[index + 1..];
            continue;
        }
        words.push(first_verb.to_owned());

        if allows_second_verb(&basename, first_verb) {
            // Clap's global options may also precede a group's subcommand.
            if basename == "mj" {
                while let Some(argument) = arguments.get(index + 1) {
                    if !argument.literal || !argument.value.starts_with('-') {
                        break;
                    }
                    let Some(consumed) =
                        known_option_arguments("mj", Some(first_verb), arguments, index + 1)
                    else {
                        break;
                    };
                    index += consumed;
                }
            }
            if let Some(argument) = arguments.get(index + 1)
                && argument.literal
                && !argument.value.starts_with('-')
                && argument.value != "--"
            {
                // `uv run` is followed by a program, which may be given as a path.
                if basename == "uv" && first_verb == "run" {
                    let name = executable_basename(&argument.value);
                    let Some(inner) = normalize_command_name(name) else {
                        break;
                    };
                    executable = inner;
                    arguments = &arguments[index + 2..];
                    continue;
                }
                words.push(argument.value.clone());
            }
        }
        break;
    }
    Some(words.join(" "))
}

/// A shell is named without its directory, and the script it runs with `-c`
/// is summarized in its own right, so `/bin/bash -c "python x.py"` reads
/// `bash -c python`. The script is parsed even when it contains an expansion,
/// because only its command names matter here.
fn summarize_shell_invocation(
    shell: &str,
    arguments: &[InvocationArgument],
    nesting: usize,
) -> String {
    let values = arguments
        .iter()
        .map(|argument| argument.value.as_str())
        .collect::<Vec<_>>();
    let Some(script) = shell_script_argument(&values) else {
        return shell.to_owned();
    };
    match summarize_shell(script, nesting + 1) {
        Some(inner) => format!("{shell} -c {inner}"),
        None => format!("{shell} -c"),
    }
}

fn is_summary_executable(basename: &str) -> bool {
    matches!(
        basename,
        "git"
            | "gh"
            | "cargo"
            | "rustup"
            | "npm"
            | "pnpm"
            | "yarn"
            | "bun"
            | "uv"
            | "pip"
            | "pip3"
            | "docker"
            | "podman"
            | "nice"
            | "timeout"
            | "ssh"
            | "mbx"
            | "mj"
            | "tmux"
    )
}

fn allows_second_verb(basename: &str, first_verb: &str) -> bool {
    match basename {
        // Only commands whose next word is always a subcommand: `git config`
        // and `git reflog` also take a key or ref there.
        "git" => matches!(
            first_verb,
            "bisect"
                | "bundle"
                | "hook"
                | "lfs"
                | "maintenance"
                | "notes"
                | "remote"
                | "sparse-checkout"
                | "stash"
                | "submodule"
                | "worktree"
        ),
        "gh" => matches!(
            first_verb,
            "alias"
                | "auth"
                | "cache"
                | "codespace"
                | "config"
                | "extension"
                | "gist"
                | "gpg-key"
                | "issue"
                | "label"
                | "org"
                | "pr"
                | "project"
                | "release"
                | "repo"
                | "ruleset"
                | "run"
                | "search"
                | "secret"
                | "ssh-key"
                | "variable"
                | "workflow"
        ),
        "docker" => matches!(
            first_verb,
            "buildx"
                | "compose"
                | "config"
                | "context"
                | "container"
                | "image"
                | "manifest"
                | "network"
                | "node"
                | "plugin"
                | "secret"
                | "service"
                | "stack"
                | "swarm"
                | "system"
                | "trust"
                | "volume"
        ),
        "podman" => matches!(
            first_verb,
            "artifact"
                | "container"
                | "farm"
                | "generate"
                | "image"
                | "machine"
                | "manifest"
                | "network"
                | "play"
                | "pod"
                | "secret"
                | "system"
                | "volume"
        ),
        "uv" => matches!(first_verb, "cache" | "pip" | "python" | "run" | "tool"),
        "npm" => matches!(first_verb, "run" | "run-script"),
        "pnpm" | "yarn" | "bun" => first_verb == "run",
        "mbx" => matches!(first_verb, "cache" | "explain" | "settings"),
        "mj" => matches!(
            first_verb,
            "daemon"
                | "doctor"
                | "ec2"
                | "image"
                | "import"
                | "recover"
                | "review"
                | "setup"
                | "ui"
                | "workspaces"
        ),
        "rustup" => matches!(
            first_verb,
            "component" | "override" | "target" | "toolchain"
        ),
        _ => false,
    }
}

fn known_option_arguments(
    basename: &str,
    group: Option<&str>,
    arguments: &[InvocationArgument],
    index: usize,
) -> Option<usize> {
    let option = arguments.get(index)?.value.as_str();
    if option == "--" {
        if matches!(basename, "nice" | "timeout" | "ssh") {
            return Some(1);
        }
        return None;
    }
    if basename == "ssh" {
        // Short flags can be bundled; a value-taking option consumes the
        // remainder of its bundle, or the next argument when there is none.
        let flags = option.strip_prefix('-')?;
        for (offset, flag) in flags.char_indices() {
            if "BbcDEeFIiJLlmOoPpQRSWw".contains(flag) {
                return if offset + flag.len_utf8() < flags.len() {
                    Some(1)
                } else {
                    arguments
                        .get(index + 1)
                        .filter(|argument| argument.literal)
                        .map(|_| 2)
                };
            }
            if !"46AaCfGgKkMNnqsTtVvXxYy".contains(flag) {
                return None;
            }
        }
        return (!flags.is_empty()).then_some(1);
    }
    let (option_name, attached_value) = option
        .split_once('=')
        .map_or((option, false), |(name, _)| (name, true));
    if basename == "nice"
        && option.starts_with('-')
        && option.len() > 1
        && option[1..].parse::<i32>().is_ok()
    {
        return Some(1);
    }
    if basename == "nice"
        && option
            .strip_prefix("-n")
            .is_some_and(|value| !value.is_empty() && value.parse::<i32>().is_ok())
    {
        return Some(1);
    }
    let attached_short_value = match basename {
        "git" => option.starts_with("-C") || option.starts_with("-c"),
        "gh" => option.starts_with("-R"),
        "docker" | "podman" => option.starts_with("-H"),
        "mj" => option.starts_with("-i"),
        "timeout" => option.starts_with("-s") || option.starts_with("-k"),
        "tmux" => ["-L", "-S", "-f", "-c", "-T"]
            .iter()
            .any(|prefix| option.starts_with(prefix)),
        _ => false,
    } && option.len() > 2;
    let takes_value = match basename {
        "git" => matches!(
            option_name,
            "-C" | "-c"
                | "--config-env"
                | "--exec-path"
                | "--git-dir"
                | "--namespace"
                | "--super-prefix"
                | "--work-tree"
        ),
        "gh" => matches!(
            option_name,
            "-R" | "--hostname" | "--repo" | "--jq" | "--template"
        ),
        "cargo" => matches!(
            option_name,
            "--manifest-path" | "--target-dir" | "--config" | "--color"
        ),
        "npm" | "pnpm" | "yarn" | "bun" => {
            matches!(
                option_name,
                "--cwd" | "--dir" | "--prefix" | "--registry" | "--userconfig"
            )
        }
        "uv" => matches!(option_name, "--directory" | "--project" | "--python"),
        "rustup" => matches!(option_name, "--toolchain"),
        "mj" => {
            matches!(option_name, "-i" | "--instance")
                || (group.is_none() && option_name == "--workspace")
        }
        "tmux" => matches!(option_name, "-L" | "-S" | "-f" | "-c" | "-T"),
        "nice" => {
            matches!(option_name, "-n" | "--adjustment")
        }
        "timeout" => matches!(option_name, "-s" | "--signal" | "-k" | "--kill-after"),
        "docker" | "podman" => matches!(
            option_name,
            "-H" | "--config" | "--connection" | "--context" | "--host" | "--log-level"
        ),
        _ => false,
    };
    if attached_short_value {
        return Some(1);
    }
    if attached_value {
        return takes_value.then_some(1);
    }
    if takes_value {
        return arguments
            .get(index + 1)
            .filter(|argument| argument.literal)
            .map(|_| 2);
    }
    let known_flag = match basename {
        "git" => matches!(
            option_name,
            "-p" | "--paginate"
                | "-P"
                | "--no-pager"
                | "--bare"
                | "--literal-pathspecs"
                | "--glob-pathspecs"
                | "--noglob-pathspecs"
                | "--icase-pathspecs"
                | "--no-optional-locks"
                | "--no-advice"
        ),
        "gh" => false,
        "cargo" => matches!(
            option_name,
            "-q" | "--quiet" | "-v" | "--verbose" | "--locked" | "--offline" | "--frozen"
        ),
        "npm" | "pnpm" | "yarn" | "bun" => {
            matches!(option_name, "-g" | "--global" | "--silent")
        }
        "uv" => matches!(
            option_name,
            "-q" | "--quiet" | "-v" | "--verbose" | "--offline"
        ),
        "rustup" => matches!(option_name, "-q" | "--quiet" | "-v" | "--verbose"),
        "docker" | "podman" => matches!(option_name, "-D" | "--debug" | "--tls"),
        "mj" => option_name == "--no-splash" || (group == Some("ui") && option_name == "--json"),
        "tmux" => matches!(
            option_name,
            "-2" | "-C" | "-CC" | "-D" | "-l" | "-N" | "-u" | "-v"
        ),
        "nice" => false,
        "timeout" => matches!(
            option_name,
            "-f" | "--foreground" | "-p" | "--preserve-status" | "-v" | "--verbose"
        ),
        _ => false,
    };
    known_flag.then_some(1)
}

fn strip_matching_quotes(value: &str) -> &str {
    value
        .strip_prefix('"')
        .and_then(|value| value.strip_suffix('"'))
        .or_else(|| {
            value
                .strip_prefix('\'')
                .and_then(|value| value.strip_suffix('\''))
        })
        .unwrap_or(value)
}

fn is_shell_operator(node: Node<'_>) -> bool {
    match node.kind() {
        ";" => true,
        "&&" | "||" => node.parent().is_some_and(|parent| parent.kind() == "list"),
        "|" | "|&" => node
            .parent()
            .is_some_and(|parent| parent.kind() == "pipeline"),
        "&" => node.parent().is_none_or(|parent| {
            !matches!(
                parent.kind(),
                "binary_expression" | "unary_expression" | "postfix_expression"
            )
        }),
        _ => false,
    }
}

fn normalize_command_name(text: &str) -> Option<String> {
    let text = text.trim();
    if text.contains('$') || text.contains('`') {
        return None;
    }
    let text = text
        .strip_prefix('"')
        .and_then(|value| value.strip_suffix('"'))
        .or_else(|| {
            text.strip_prefix('\'')
                .and_then(|value| value.strip_suffix('\''))
        })
        .unwrap_or(text);
    (!text.is_empty()).then(|| text.to_owned())
}

fn join_shell_tokens(tokens: Vec<String>) -> String {
    let mut output = String::new();
    for token in tokens {
        match token.as_str() {
            "(" => {
                if !output.is_empty() && !output.ends_with(' ') {
                    output.push(' ');
                }
                output.push('(');
            }
            ")" => {
                output = output.trim_end().to_owned();
                output.push(')');
            }
            _ => {
                if !output.is_empty() && !output.ends_with(' ') && !output.ends_with('(') {
                    output.push(' ');
                }
                output.push_str(&token);
            }
        }
    }
    output
}

/// Read string arguments as text, including their real line breaks. Other
/// values keep their JSON structure; the renderer wraps rather than clips it.
pub fn tool_input_text(input: &Value) -> String {
    fn value_text(value: &Value) -> String {
        match value {
            Value::String(text) => text.clone(),
            _ => serde_json::to_string_pretty(value)
                .expect("tool arguments are serializable JSON values"),
        }
    }

    let text = match input {
        Value::Object(fields) if !fields.is_empty() => fields
            .iter()
            .map(|(name, value)| format!("{name}:\n{}", value_text(value)))
            .collect::<Vec<_>>()
            .join("\n\n"),
        _ => value_text(input),
    };
    sanitize_terminal_text(&text)
}

pub fn tool_content_details(
    content: &[ToolCallContent],
    terminal_outputs: &[TerminalOutputRecord],
    raw_output: Option<&serde_json::Value>,
    status: ToolStatus,
) -> Vec<String> {
    let terminal_finished = |record: &TerminalOutputRecord| {
        !matches!(status, ToolStatus::Pending | ToolStatus::Running)
            || record.exit_code.is_some()
            || record.signal.is_some()
    };
    let terminal_detail = |record: &TerminalOutputRecord| {
        if !terminal_finished(record) {
            if record.truncated {
                format!("{}\noutput truncated", record.output.text())
            } else {
                record.output.text().into_owned()
            }
        } else {
            terminal_output_detail(record)
        }
    };
    let mut details = Vec::new();
    let mut referenced: Vec<&str> = Vec::new();
    for item in content {
        let detail = match item {
            ToolCallContent::Content(content) => content_block_text(&content.content),
            ToolCallContent::Diff(_) => None,
            // Kimi-style agents send a terminal reference and no textual copy
            // of the output, so the record hel captured is the only thing a
            // reader ever sees. Until the terminal is reaped there is none.
            ToolCallContent::Terminal(terminal) => {
                let terminal_id = terminal.terminal_id.0.as_ref();
                referenced.push(terminal_id);
                Some(
                    terminal_outputs
                        .iter()
                        .find(|record| record.terminal_id.as_str() == terminal_id)
                        .map(terminal_detail)
                        .or_else(|| raw_output.and_then(raw_output_terminal_detail))
                        .unwrap_or_else(|| format!("terminal {}", terminal.terminal_id)),
                )
            }
            _ => None,
        };
        if let Some(detail) = detail {
            details.push(sanitize_terminal_text(&detail));
        }
    }
    // Grok-style agents name the terminal on a mid-flight update and then
    // replace `content` wholesale without it, so the output hel captured has
    // nothing in the final call pointing at it. Show it rather than lose it.
    for record in terminal_outputs {
        if referenced.contains(&record.terminal_id.as_str()) {
            continue;
        }
        let output = sanitize_terminal_text(&record.output.text());
        if !output.is_empty() && details.iter().any(|detail| detail == &output) {
            // Kimi sends the captured stdout as ordinary tool content and in
            // its raw result. Keep the exit summary without printing those
            // same bytes a second time in Raw mode.
            if terminal_finished(record) {
                details.push(terminal_exit_summary(record));
            }
        } else {
            details.push(sanitize_terminal_text(&terminal_detail(record)));
        }
    }
    details
}

/// Read a textual diagnostic from an ACP provider-specific `rawOutput.error`.
/// Other raw output is deliberately not exposed here: successful result
/// payloads can contain arbitrary data and belong to the tool-specific view.
pub fn tool_error_detail(raw_output: Option<&Value>) -> Option<String> {
    let error = raw_output?.get("error")?;
    if error.is_null() {
        return None;
    }
    let text = match error {
        Value::String(text) => text.clone(),
        _ => serde_json::to_string_pretty(error)
            .expect("tool diagnostics are serializable JSON values"),
    };
    (!text.is_empty()).then(|| sanitize_terminal_text(&text))
}

/// The output codex reports for a terminal it ran itself. Codex names its own
/// server-side terminal, which hel never opened and has no record for, and
/// puts the text in `rawOutput`; reading it here keeps such a call from
/// rendering as a bare terminal id.
fn raw_output_terminal_detail(raw_output: &serde_json::Value) -> Option<String> {
    let output = raw_output.get("formatted_output")?.as_str()?;
    let Some(exit_code) = raw_output
        .get("exit_code")
        .and_then(serde_json::Value::as_i64)
    else {
        return Some(output.to_owned());
    };
    let summary = format!("exited {exit_code}");
    if output.is_empty() {
        return Some(summary);
    }
    Some(format!("{output}\n{summary}"))
}

/// One terminal's output followed by how it ended.
pub fn terminal_output_detail(record: &TerminalOutputRecord) -> String {
    let summary = terminal_exit_summary(record);
    if record.output.is_empty() {
        return summary;
    }
    format!("{}\n{summary}", record.output.text())
}

/// How a terminal ended, in one line.
fn terminal_exit_summary(record: &TerminalOutputRecord) -> String {
    let mut summary = match (record.exit_code, &record.signal) {
        (_, Some(signal)) => format!("killed by {signal}"),
        (Some(code), None) => format!("exited {code}"),
        (None, None) => "exit status unavailable".to_owned(),
    };
    if record.truncated {
        summary.push_str(" · output truncated");
    }
    summary
}

pub fn tool_diff_paths(content: &[ToolCallContent]) -> Vec<String> {
    content
        .iter()
        .filter_map(|item| match item {
            ToolCallContent::Diff(diff) => Some(diff.path.display().to_string()),
            _ => None,
        })
        .collect()
}

pub fn tool_location_details(locations: &[ToolCallLocation]) -> Vec<String> {
    locations
        .iter()
        .map(|location| match location.line {
            Some(line) => format!("{}:{line}", location.path.display()),
            None => location.path.display().to_string(),
        })
        .collect()
}

/// Append streamed agent or thought text to the transcript, merging it into
/// the entry it continues so a message arrives as one entry rather than one
/// per chunk.
pub(crate) fn push_streamed_entry(
    entries: &mut Vec<ChatEntry>,
    seq: u64,
    recorded_at_ms: Option<i64>,
    role: ChatRole,
    message_id: Option<String>,
    text: &str,
) {
    let text = sanitize_terminal_text(text);
    if let Some(last) = entries.last_mut()
        && last.role == role
        && (role == ChatRole::Thought || last.message_id == message_id)
    {
        last.touch(seq);
        if role == ChatRole::Thought
            && last.message_id != message_id
            && !last.text.is_empty()
            && !text.is_empty()
        {
            while last.text.ends_with('\n') {
                last.text.pop();
            }
            last.text.push('\n');
            last.text.push_str(text.trim_start_matches('\n'));
        } else {
            last.text.push_str(&text);
        }
        return;
    }
    let mut entry = ChatEntry::plain(seq, role, text).with_recorded_at(recorded_at_ms);
    entry.message_id = message_id;
    entries.push(entry);
}

/// Apply the transcript-visible part of one ACP session update. Returns the
/// update again when it changes the session surface rather than the
/// transcript, so the chat view handles those without decoding twice.
pub fn apply_session_update_to_entries(
    entries: &mut Vec<ChatEntry>,
    seq: u64,
    recorded_at_ms: Option<i64>,
    update: SessionUpdate,
) -> Option<SessionUpdate> {
    match update {
        SessionUpdate::AgentMessageChunk(chunk) => {
            let message_id = chunk.message_id.map(|id| id.to_string());
            if let Some(text) = content_block_text(&chunk.content) {
                push_streamed_entry(
                    entries,
                    seq,
                    recorded_at_ms,
                    ChatRole::Agent,
                    message_id,
                    &text,
                );
            }
        }
        SessionUpdate::AgentThoughtChunk(chunk) => {
            let message_id = chunk.message_id.map(|id| id.to_string());
            if let Some(text) = content_block_text(&chunk.content) {
                push_streamed_entry(
                    entries,
                    seq,
                    recorded_at_ms,
                    ChatRole::Thought,
                    message_id,
                    &text,
                );
            }
        }
        // PromptAccepted is the canonical local user-message event. ACP
        // user chunks would duplicate it during replay.
        SessionUpdate::UserMessageChunk(_) => {}
        SessionUpdate::ToolCall(call) => {
            let presentation = tool_call_presentation(&call);
            let mut entry = ChatEntry::tool(
                seq,
                call.title,
                Some(call.tool_call_id.to_string()),
                tool_status(&call.status),
            )
            .with_recorded_at(recorded_at_ms);
            mark_tool_end(&mut entry, recorded_at_ms);
            entry.tool_summary = Some(presentation.summary.clone());
            entry.tool_presentation = Some(presentation);
            entry.tool_input = call.raw_input;
            entry.tool_error = tool_error_detail(call.raw_output.as_ref());
            entry.tool_content = tool_content_details(
                &call.content,
                &[],
                call.raw_output.as_ref(),
                tool_status(&call.status),
            );
            entry.tool_diffstats = tool_diff_paths(&call.content);
            entry.tool_locations = tool_location_details(&call.locations);
            entries.push(entry);
        }
        SessionUpdate::ToolCallUpdate(update) => {
            let tool_call_id = update.tool_call_id.to_string();
            let entry = entries.iter_mut().rev().find(|entry| {
                entry.role == ChatRole::Tool
                    && entry.tool_call_id.as_deref() == Some(tool_call_id.as_str())
            })?;
            entry.touch(seq);
            let kind = update.fields.kind;
            let raw_input = update.fields.raw_input.clone();
            let raw_output = update.fields.raw_output.clone();
            if let Some(input) = &raw_input {
                entry.tool_input = Some(input.clone());
            }
            if let Some(raw_output) = &raw_output {
                entry.tool_error = tool_error_detail(Some(raw_output));
            }
            if let Some(title) = update.fields.title {
                entry.text = sanitize_terminal_text(&title);
            }
            if let Some(status) = update.fields.status {
                entry.tool_status = Some(tool_status(&status));
                mark_tool_end(entry, recorded_at_ms);
            }
            if let Some(content) = update.fields.content {
                entry.tool_content = tool_content_details(
                    &content,
                    &[],
                    raw_output.as_ref(),
                    entry.tool_status.unwrap_or(ToolStatus::Pending),
                );
                entry.tool_diffstats = tool_diff_paths(&content);
            }
            if let Some(locations) = update.fields.locations {
                entry.tool_locations = tool_location_details(&locations);
            }
            let presentation = update_tool_call_presentation(
                entry.tool_presentation.as_ref(),
                &entry.text,
                kind,
                raw_input.as_ref(),
                raw_output.as_ref(),
            );
            entry.tool_summary = Some(presentation.summary.clone());
            entry.tool_presentation = Some(presentation);
        }
        SessionUpdate::Plan(plan) => {
            let lines = plan
                .entries
                .into_iter()
                .map(|entry| PlanLine {
                    text: sanitize_terminal_text(&entry.content),
                    status: plan_status(&entry.status),
                })
                .collect();
            // Turn order, not authorship: a plan made after any prompt,
            // including one Mjolnir submitted, belongs below that prompt.
            let latest_user_seq = entries
                .iter()
                .rev()
                .find(|entry| entry.role == ChatRole::User)
                .map_or(0, |entry| entry.seq);
            if let Some(entry) = entries
                .iter_mut()
                .rev()
                .find(|entry| entry.role == ChatRole::Plan && entry.seq > latest_user_seq)
            {
                entry.touch(seq);
                entry.plan = lines;
            } else {
                entries.push(ChatEntry::plan(seq, lines));
            }
        }
        other => return Some(other),
    }
    None
}

/// Record when a tool call finished, the time of the event that finished it.
fn mark_tool_end(entry: &mut ChatEntry, recorded_at_ms: Option<i64>) {
    entry.tool_ended_at_ms = match entry.tool_status {
        Some(ToolStatus::Completed | ToolStatus::Failed) => recorded_at_ms,
        _ => None,
    };
}

/// Apply the transcript-visible part of one persisted runtime event. Returns
/// the event again when it only configures the session surface, which is the
/// chat view's business rather than the transcript's.
pub fn apply_runtime_event_to_entries(
    entries: &mut Vec<ChatEntry>,
    seq: u64,
    recorded_at_ms: Option<i64>,
    runtime: RuntimeEvent,
) -> Option<RuntimeEvent> {
    match runtime {
        RuntimeEvent::SessionUpdate { update } => {
            let parsed = match serde_json::from_value::<SessionUpdate>(update.clone()) {
                Ok(parsed) => parsed,
                Err(error) => {
                    tracing::debug!(%error, "ignoring invalid ACP session update");
                    return None;
                }
            };
            apply_session_update_to_entries(entries, seq, recorded_at_ms, parsed)
                .map(|_| RuntimeEvent::SessionUpdate { update })
        }
        RuntimeEvent::Warning { message } | RuntimeEvent::SessionFault { message } => {
            entries.push(ChatEntry::plain(
                seq,
                ChatRole::System,
                format!("warning: {message}"),
            ));
            None
        }
        RuntimeEvent::ConfigApplied { key, value, .. } => {
            entries.push(ChatEntry::plain(
                seq,
                ChatRole::System,
                format!("{key} set to {value}"),
            ));
            None
        }
        RuntimeEvent::SessionStarted { resumed: false, .. } => {
            entries.push(ChatEntry::plain(
                seq,
                ChatRole::System,
                "harness session started",
            ));
            None
        }
        RuntimeEvent::SessionStarted { resumed: true, .. } => None,
        RuntimeEvent::ElicitationResolved { action, .. }
            if action == mj_core::elicitation::OPERATOR_AWAY_ACTION =>
        {
            None
        }
        RuntimeEvent::ElicitationResolved {
            reply: Some(reply), ..
        } => {
            let mut entry =
                ChatEntry::plain(seq, ChatRole::User, reply).with_recorded_at(recorded_at_ms);
            entry.message_id = Some(format!("{ELICITATION_REPLY_ITEM_PREFIX}{seq}"));
            entries.push(entry);
            None
        }
        other => Some(other),
    }
}

/// One transcript item flattened to the text a reader would see.
///
/// A caller that wants the structure reads the body itself; this is the plain
/// reading, built from the same flatteners every other surface uses so that a
/// tool call reads as the command it ran rather than as JSON.
pub fn transcript_item_text(item: &TranscriptItem) -> String {
    transcript_item_text_with_outputs(item, &TerminalOutputs::of([item]))
}

pub fn transcript_item_text_with_outputs(
    item: &TranscriptItem,
    outputs: &TerminalOutputs<'_>,
) -> String {
    match &item.body {
        TranscriptBody::User { content } => {
            sanitize_terminal_text(&materialized_content_text(content))
        }
        TranscriptBody::Message { event } => format!(
            "{}\n\n{}",
            event.message_label(),
            mj_core::transcript::sanitize_terminal_text(
                event.message_text().expect("message entry metadata")
            )
        ),
        TranscriptBody::Agent { chunks, .. } | TranscriptBody::Thought { chunks, .. } => {
            materialized_chunks_text(chunks)
        }
        TranscriptBody::Tool {
            call, presentation, ..
        } => {
            let Ok(call) = call.decode() else {
                return "[invalid tool call]".to_owned();
            };
            let mut text = materialized_tool_call_presentation(presentation.as_deref(), &call)
                .summary
                .clone();
            if text.trim().is_empty() {
                text = call.title.clone();
            }
            for record in outputs.for_tool(&item.stable_id).iter() {
                text.push('\n');
                text.push_str(&terminal_output_detail(record));
            }
            sanitize_terminal_text(&text)
        }
        TranscriptBody::TerminalOutput { record, .. } => {
            if outputs.shown_under_tool(&record.terminal_id) {
                return String::new();
            }
            sanitize_terminal_text(&terminal_output_detail(record))
        }
        TranscriptBody::Plan { plan } => {
            let Ok(plan) = agent_client_protocol::v1::schema::Plan::deserialize(plan) else {
                return String::new();
            };
            plan.entries
                .iter()
                .map(|entry| {
                    let status = match plan_status(&entry.status) {
                        PlanStatus::Pending => "pending",
                        PlanStatus::Running => "running",
                        PlanStatus::Completed => "completed",
                    };
                    format!("[{status}] {}", sanitize_terminal_text(&entry.content))
                })
                .collect::<Vec<_>>()
                .join("\n")
        }
        TranscriptBody::PlanProposal { plan, .. } => sanitize_terminal_text(plan),
        TranscriptBody::System { text } => sanitize_terminal_text(text),
    }
}

pub(crate) fn compute_tool_diffstats(content: &[ToolCallContent]) -> Vec<String> {
    content
        .iter()
        .filter_map(|item| match item {
            ToolCallContent::Diff(diff) => Some(format_diffstat(diff)),
            _ => None,
        })
        .collect()
}

pub fn materialized_tool_diffstats(item: &TranscriptItem) -> Option<Vec<String>> {
    let TranscriptBody::Tool { call, .. } = &item.body else {
        return None;
    };
    let call = match call.decode() {
        Ok(call) => call,
        Err(error) => {
            tracing::warn!(
                stable_id = %item.stable_id,
                %error,
                "could not decode a stored tool call while reading diff summary"
            );
            return None;
        }
    };
    if !matches!(
        tool_status(&call.status),
        ToolStatus::Completed | ToolStatus::Failed
    ) {
        return None;
    }
    let diffstats = compute_tool_diffstats(&call.content);
    (!diffstats.is_empty()).then_some(diffstats)
}

fn format_diffstat(diff: &agent_client_protocol::v1::schema::Diff) -> String {
    // A diff recorded since `diff` landed already carries its counts, so
    // this is a lookup. An older record still holds both file copies and is
    // diffed here on demand.
    let patch = mj_core::diff::patch_of(diff);
    format!(
        "{}  +{} −{}",
        diff.path.display(),
        patch.insertions,
        patch.deletions
    )
}

#[cfg(test)]
mod tests {
    use super::*;
    use agent_client_protocol::v1::schema::{ToolCall, ToolCallStatus, ToolCallUpdate};
    use serde_json::json;

    #[test]
    fn standalone_terminal_retention_preserves_multibyte_error_and_outcome() {
        let first_error = format!("error {}", "界".repeat(100));
        let mut body = TranscriptBody::terminal_output(TerminalOutputRecord {
            terminal_id: "term-1".into(),
            output: format!("   \n  {first_error}\n{}\n", "stdout\n".repeat(10_000)).into(),
            truncated: true,
            exit_code: Some(137),
            signal: Some("SIGKILL".into()),
        });

        assert!(compact_transcript_body_for_retention(&mut body));
        assert!(!compact_transcript_body_for_retention(&mut body));
        let compact = serde_json::to_vec(&body).unwrap();
        assert!(compact.len() < 1024);
        let TranscriptBody::TerminalOutput {
            record,
            output_line_count,
            first_error_line,
            detail_trimmed,
        } = serde_json::from_slice(&compact).unwrap()
        else {
            panic!("expected a terminal record")
        };
        assert!(record.output.is_empty());
        assert_eq!(record.exit_code, Some(137));
        assert_eq!(record.signal.as_deref(), Some("SIGKILL"));
        assert!(record.truncated);
        assert_eq!(output_line_count, Some(10_003));
        assert_eq!(first_error_line.as_deref(), Some(&first_error[..255]));
        assert!(detail_trimmed);
    }

    #[test]
    fn a_live_tool_call_records_when_it_started_and_ended() {
        let mut entries = Vec::new();
        let call = ToolCall::new("tool-1", "cargo test").status(ToolCallStatus::InProgress);
        apply_session_update_to_entries(
            &mut entries,
            1,
            Some(1_000),
            SessionUpdate::ToolCall(call),
        );
        assert_eq!(entries[0].recorded_at_ms, Some(1_000));
        assert_eq!(entries[0].tool_ended_at_ms, None);

        let finish = SessionUpdate::ToolCallUpdate(ToolCallUpdate::new(
            "tool-1",
            ToolCallUpdateFields::new().status(ToolCallStatus::Completed),
        ));
        apply_session_update_to_entries(&mut entries, 2, Some(91_000), finish);
        assert_eq!(entries[0].recorded_at_ms, Some(1_000));
        assert_eq!(entries[0].tool_ended_at_ms, Some(91_000));
    }

    /// I1-18: Claude's question tool is titled with the question itself. Its
    /// row showed only "Which"; it must show the whole question.
    // Hard-won: e570799ccc: a question-tool row displayed only its first word.
    #[test]
    fn a_question_tool_is_summarized_by_its_whole_question() {
        let call = ToolCall::new("ask", "Which file name should I use for the new file?")
            .raw_input(json!({"questions": [{"question": "Which file name should I use for the new file?", "header": "File name"}]}));
        assert_eq!(
            tool_call_presentation(&call).summary,
            "Which file name should I use for the new file?"
        );
        let read = ToolCall::new("read", "Read src/lib.rs");
        assert_eq!(tool_call_presentation(&read).summary, "Read");
        let stale = ToolCallPresentation {
            summary: "Which".into(),
            source: call.title.clone().into(),
            source_kind: ToolSummarySourceKind::Title,
            tool_kind: ToolKind::Other,
            summary_version: 1,
            ..Default::default()
        };
        assert_eq!(
            materialized_tool_call_presentation(Some(&stale), &call).summary,
            "Which file name should I use for the new file?",
            "stored rows written by the old rules are repaired"
        );
    }

    fn execute_summary(command: serde_json::Value) -> String {
        let call = ToolCall::new("argv", "Bash")
            .kind(ToolKind::Execute)
            .raw_input(command);
        tool_call_presentation(&call).summary
    }

    #[test]
    fn unknown_leading_options_make_verb_position_ambiguous() {
        assert_eq!(
            execute_summary(json!({"command": ["git", "--mystery", "status"]})),
            "git"
        );
        assert_eq!(
            execute_summary(json!({"command": ["cargo", "--mystery", "test"]})),
            "cargo"
        );
    }

    #[test]
    fn git_commands_with_nested_subcommands_show_both_verbs() {
        let cases = [
            ("git worktree add ../x mj/session", "git worktree add"),
            ("git -C repo worktree list", "git worktree list"),
            ("git stash push -u -m tag", "git stash push"),
            ("git stash", "git stash"),
            ("git remote -v", "git remote"),
            ("git bisect good abc123", "git bisect good"),
            ("git stash -- src", "git stash"),
            ("git log origin/master", "git log"),
            ("git config user.name", "git config"),
        ];
        for (command, summary) in cases {
            assert_eq!(
                execute_summary(json!({"command": command})),
                summary,
                "{command}"
            );
        }
    }

    #[test]
    fn project_tools_and_script_runners_show_their_subcommands() {
        let cases = [
            ("mbx nextest run -p brokk-mj-tui", "mbx nextest"),
            ("mbx +1.91 build bifrost", "mbx build"),
            ("mbx cache stats --json", "mbx cache stats"),
            ("mj daemon restart", "mj daemon restart"),
            (
                "mj -i test --workspace hel daemon status",
                "mj daemon status",
            ),
            ("mj transcript abc123", "mj transcript"),
            ("tmux -L mjv-e send-keys -t 0 q", "tmux send-keys"),
            ("tmux -Lmjv capture-pane -p", "tmux capture-pane"),
            ("tmux -S /tmp/sock -2 new-session -d", "tmux new-session"),
            ("uv run pytest -q", "uv run pytest"),
            ("uv run ./scripts/check.py", "uv run check.py"),
            ("uv run --with x pytest", "uv run"),
            ("npm run build", "npm run build"),
            ("npm run-script test:e2e", "npm run-script test:e2e"),
            ("pnpm run lint", "pnpm run lint"),
            ("npm test", "npm test"),
        ];
        for (command, summary) in cases {
            assert_eq!(
                execute_summary(json!({"command": command})),
                summary,
                "{command}"
            );
        }
    }

    #[test]
    fn a_nested_shell_is_named_without_its_path_and_shows_its_script() {
        let cases = [
            ("cd dir && bash -c 'python x.py'", "cd && bash -c python"),
            (
                "/bin/bash -c \"python x.py\" | tee log",
                "bash -c python | tee",
            ),
            (
                "true; /usr/bin/zsh -lc 'git status && cargo test'",
                "true ; zsh -c git status && cargo test",
            ),
            ("bash -c \"$script\"", "bash -c"),
            ("/bin/bash script.sh", "bash"),
            (
                "bash -c 'bash -c \"uv run pytest\"'",
                "bash -c uv run pytest",
            ),
        ];
        for (command, summary) in cases {
            assert_eq!(
                execute_summary(json!({"command": command})),
                summary,
                "{command}"
            );
        }
        // An argv shell call already stands for its script.
        assert_eq!(
            execute_summary(json!({"command": ["/bin/bash", "-lc", "python x.py"]})),
            "python"
        );
        assert_eq!(
            execute_summary(json!({"command": ["/bin/zsh", "script.sh"]})),
            "zsh"
        );
    }

    /// Codex reports a command that went through its approval path as one
    /// string with its shell wrapper. The same script reads the same whether
    /// the wrapper is there or not.
    #[test]
    fn a_command_that_is_only_a_shell_wrapper_stands_for_its_script() {
        let script = "python3 - <<'PY'\nprint(\"x\")\nPY";
        let wrapped = format!(
            "/bin/bash -lc \"{}\"",
            script.replace('\\', "\\\\").replace('"', "\\\"")
        );
        let presentation = |command: &str| {
            tool_call_presentation(
                &ToolCall::new("call", "Bash")
                    .kind(ToolKind::Execute)
                    .raw_input(json!({ "command": command })),
            )
        };
        assert_eq!(presentation(script).summary, "python3");
        assert_eq!(presentation(&wrapped).summary, "python3");
        assert_eq!(presentation(&wrapped).source.text(), script);

        let cases = [
            ("bash -c 'python x.py'", "python"),
            (
                "/usr/bin/zsh -lc 'git status && cargo test'",
                "git status && cargo test",
            ),
            ("bash -c \"cd $dir && make\"", "cd && make"),
            ("bash -c 'cargo test' arg0", "cargo test"),
            // Codex's quoting of a script with both kinds of quote.
            (
                "/bin/bash -lc \"rg -n '\"'^fn'\"' src | head\"",
                "rg | head",
            ),
            // An environment assignment is part of what the command does.
            ("FOO=1 bash -c 'cargo test'", "bash -c cargo test"),
        ];
        for (command, summary) in cases {
            assert_eq!(presentation(command).summary, summary, "{command}");
        }
    }

    /// Retention drops a finished call's raw input. Rebuilding its summary
    /// from the title alone would lose what the input said.
    #[test]
    fn a_summary_whose_input_retention_dropped_is_kept() {
        let compacted = ToolCall::new("call", "Bash").kind(ToolKind::Execute);
        let stale = ToolCallPresentation {
            summary: "cargo test".into(),
            source: "cargo test --workspace".into(),
            source_kind: ToolSummarySourceKind::RawInput,
            tool_kind: ToolKind::Execute,
            summary_version: 0,
            ..Default::default()
        };
        assert_eq!(
            materialized_tool_call_presentation(Some(&stale), &compacted),
            stale
        );
        let titled = ToolCallPresentation {
            source_kind: ToolSummarySourceKind::Title,
            ..stale
        };
        assert_eq!(
            materialized_tool_call_presentation(Some(&titled), &compacted).summary,
            "Bash"
        );
    }

    #[test]
    fn quoted_and_dynamic_shell_verbs_are_distinguished() {
        let quoted = ToolCall::new("quoted", "Bash")
            .kind(ToolKind::Execute)
            .raw_input(json!({"command": "git \"status\""}));
        assert_eq!(tool_call_presentation(&quoted).summary, "git status");

        let dynamic = ToolCall::new("dynamic", "Bash")
            .kind(ToolKind::Execute)
            .raw_input(json!({"command": "git \"$verb\""}));
        assert_eq!(tool_call_presentation(&dynamic).summary, "git");

        let dynamic_name = ToolCall::new("dynamic-name", "Bash")
            .kind(ToolKind::Execute)
            .raw_input(json!({"command": "$command status"}));
        assert_eq!(tool_call_presentation(&dynamic_name).summary, "Bash");
    }

    /// One command named by an expansion does not hide the rest of the
    /// script, and an assignment on its own reads as what it substitutes.
    #[test]
    fn shell_summary_keeps_the_commands_around_an_unnamed_one() {
        let presentation = |command: &str| {
            tool_call_presentation(
                &ToolCall::new("call", "Bash")
                    .kind(ToolKind::Execute)
                    .raw_input(json!({ "command": command })),
            )
            .summary
        };
        let cases = [
            (
                "T=$(git grep -l 'facts' -- tests | head -1); echo \"file: $T\"; \
                 S=$(echo $T | cut -d/ -f2); E=\"env -u CARGO\"; \
                 $E X=1 cargo nextest run --test $S 2>&1 | grep -E 'FAIL'; \
                 $E cargo clippy 2>&1 | grep -E '^error' | head -3",
                "git grep | head ; echo ; echo | cut ; … | grep ; … | grep | head",
            ),
            ("export T=\"$(git rev-parse HEAD)\"", "git rev-parse"),
            ("A=1 B=$(date)", "date"),
            ("cd dir && $runner test", "cd && …"),
            ("FOO=bar env -i echo $(printf hi)", "env"),
            ("E=x", "Bash"),
        ];
        for (command, summary) in cases {
            assert_eq!(presentation(command), summary, "{command}");
        }
    }

    #[test]
    fn shell_summary_skips_assignments_arguments_and_nested_substitutions() {
        let call = ToolCall::new("call", "Bash")
            .kind(ToolKind::Execute)
            .raw_input(json!({
                "command": "FOO=bar env -i bash -c \"echo $(printf hi)\""
            }));
        assert_eq!(tool_call_presentation(&call).summary, "env");

        let subshell = ToolCall::new("subshell", "Bash")
            .kind(ToolKind::Execute)
            .raw_input(json!({
                "command": "(cd dir && python x.py) | cat"
            }));
        assert_eq!(
            tool_call_presentation(&subshell).summary,
            "(cd && python) | cat"
        );
    }

    #[test]
    fn shell_summary_keeps_list_pipeline_and_background_operators() {
        let simple = ToolCall::new("call-1", "Bash")
            .kind(ToolKind::Execute)
            .raw_input(json!({
                "command": "cd dir && python x.py | cat | wc ; print ok"
            }));
        let presentation = tool_call_presentation(&simple);
        assert_eq!(presentation.summary, "cd && python | cat | wc ; print");
        assert_eq!(presentation.source_kind, ToolSummarySourceKind::RawInput);

        let call = ToolCall::new("operators", "Bash")
            .kind(ToolKind::Execute)
            .raw_input(json!({
                "command": "'printf' '%s' hi >out |& sed s/hi/bye/ || echo failed & wait; cat <in"
            }));

        assert_eq!(
            tool_call_presentation(&call).summary,
            "printf |& sed || echo & wait ; cat"
        );
    }

    #[test]
    fn shell_summary_removes_structural_loop_and_group_separators() {
        let call = ToolCall::new("compound", "Bash")
            .kind(ToolKind::Execute)
            .raw_input(json!({
                "command": "for file in a b; do rm \"$file\"; done; mkdir -p out; nice -n 10 python3 script.py"
            }));

        assert_eq!(
            tool_call_presentation(&call).summary,
            "rm ; mkdir ; nice python3"
        );

        let conditional = ToolCall::new("conditional", "Bash")
            .kind(ToolKind::Execute)
            .raw_input(json!({
                "command": "if test -f foo; then rm foo; fi; { mkdir bar; echo done; }"
            }));
        assert_eq!(
            tool_call_presentation(&conditional).summary,
            "test ; rm ; mkdir ; echo"
        );

        let case_statement = ToolCall::new("case", "Bash")
            .kind(ToolKind::Execute)
            .raw_input(json!({
                "command": "echo start; case x in a|b) echo branch;; esac; echo done"
            }));
        assert_eq!(
            tool_call_presentation(&case_statement).summary,
            "echo ; echo ; echo"
        );
    }

    #[test]
    fn shell_summary_handles_a_loop_with_a_leading_pipeline_and_nice() {
        let call = ToolCall::new("live-loop-shape", "Bash")
            .kind(ToolKind::Execute)
            .raw_input(json!({
                "command": "cd /tmp && for spec in a b; do set -- $spec; rm \"$spec\"; mkdir -p \"$spec\"; nice -n 10 ./bin/bifrost \"$spec\"; echo \"$spec\"; done; python3 script.py"
            }));

        assert_eq!(
            tool_call_presentation(&call).summary,
            "cd && set ; rm ; mkdir ; nice bifrost ; echo ; python3"
        );
    }

    #[test]
    fn shell_summary_uses_executable_basename() {
        for (command, expected) in [
            (
                json!("/home/jonathan/Projects/i2m-simple/.venv/bin/python script.py"),
                "python",
            ),
            (
                json!([
                    "/home/jonathan/Projects/i2m-simple/.venv/bin/python",
                    "-m",
                    "pytest"
                ]),
                "python",
            ),
            (json!("./.venv/bin/python script.py"), "python"),
            (json!("/usr/local/bin/git -C repo status"), "git status"),
            (
                json!("/bin/bash -lc '/home/jonathan/Projects/i2m-simple/.venv/bin/python a.py'"),
                "python",
            ),
            (
                json!(r"'C:\Users\dev\.venv\Scripts\python.exe' script.py"),
                "python.exe",
            ),
            (
                json!(r"'/tmp/tools/report\python' script.py"),
                r"report\python",
            ),
            (json!(r"'/tmp/tools/my\bash' -c 'echo hi'"), r"my\bash"),
            (json!(r"/opt/bin/my\ script arg"), r"my\ script"),
            (json!(r"my\ script arg"), r"my\ script"),
            (json!("/foo/bar/ arg"), "bar"),
            (json!("/ arg"), "/"),
        ] {
            let call = ToolCall::new("basename", "Bash")
                .kind(ToolKind::Execute)
                .raw_input(json!({ "command": command }));
            assert_eq!(
                tool_call_presentation(&call).summary,
                expected,
                "command: {command}"
            );
        }

        let source = "/home/jonathan/Projects/i2m-simple/.venv/bin/python script.py";
        let call = ToolCall::new("cached-path", "Bash")
            .kind(ToolKind::Execute)
            .raw_input(json!({ "command": source }));
        let stale = ToolCallPresentation {
            summary: "/home/jonathan/Projects/i2m-simple/.venv/bin/python".into(),
            source: source.into(),
            source_kind: ToolSummarySourceKind::RawInput,
            tool_kind: ToolKind::Execute,
            summary_version: 12,
            ..Default::default()
        };
        let repaired = materialized_tool_call_presentation(Some(&stale), &call);
        assert_eq!(repaired.summary, "python");
        assert_eq!(repaired.summary_version, TOOL_SUMMARY_VERSION);
    }

    #[test]
    fn shell_summary_inserts_a_separator_after_a_heredoc() {
        let call = ToolCall::new("heredoc", "Bash")
            .kind(ToolKind::Execute)
            .raw_input(json!({
                "command": "python3 <<'PYEOF'\nprint(\"x\")\nPYEOF\ngrep -n x file | head"
            }));

        assert_eq!(
            tool_call_presentation(&call).summary,
            "python3 ; grep | head"
        );
    }

    #[test]
    fn materialized_summary_from_an_older_parser_is_repaired() {
        let source = "python3 <<'PYEOF'\nprint(\"x\")\nPYEOF\ngrep -n x file | head";
        let call = ToolCall::new("heredoc", "Bash")
            .kind(ToolKind::Execute)
            .raw_input(json!({ "command": source }));
        let stale = ToolCallPresentation {
            summary: "python3 grep | head".into(),
            source: source.into(),
            source_kind: ToolSummarySourceKind::RawInput,
            tool_kind: ToolKind::Execute,
            summary_version: 0,
            ..Default::default()
        };

        let repaired = materialized_tool_call_presentation(Some(&stale), &call);
        assert_eq!(repaired.summary, "python3 ; grep | head");
        assert_eq!(repaired.summary_version, TOOL_SUMMARY_VERSION);

        let mut current = repaired;
        current.summary = "stored current summary".into();
        assert_eq!(
            materialized_tool_call_presentation(Some(&current), &call).summary,
            "stored current summary"
        );
    }

    #[test]
    fn execute_summary_bounds_the_retained_source_before_parsing() {
        let command = format!("echo {}", "argument".repeat(TOOL_SUMMARY_SOURCE_BYTES));
        let call = ToolCall::new("bounded", "Bash")
            .kind(ToolKind::Execute)
            .raw_input(json!({ "command": command }));

        let presentation = tool_call_presentation(&call);
        assert_eq!(presentation.source.len(), TOOL_SUMMARY_SOURCE_BYTES);
        assert_eq!(presentation.summary, "echo");
    }

    #[test]
    fn title_wrappers_and_malformed_shell_fall_back_safely() {
        let wrapped = ToolCall::new("wrapped", "Running: ls -la").kind(ToolKind::Execute);
        assert_eq!(tool_call_presentation(&wrapped).summary, "ls");

        let malformed = ToolCall::new("bad", "Bash")
            .kind(ToolKind::Execute)
            .raw_input(json!({"command": "cd && ("}));
        assert_eq!(tool_call_presentation(&malformed).summary, "Bash");
    }

    #[test]
    fn tool_display_title_strips_run_prefix_for_tool_names_only() {
        for (raw, expected) in [
            ("Run update_steps", "update_steps"),
            (
                "Run update_steps [in_progress]",
                "update_steps [in_progress]",
            ),
            ("Run manage_task", "manage_task"),
            ("Run default_api:update_steps", "default_api:update_steps"),
            ("Run mcp_mj-agents_spawn_worker", "mj_spawn_worker"),
            (
                "Run mcp_mj-agents_spawn_worker [in_progress]",
                "mj_spawn_worker [in_progress]",
            ),
            ("Run mcp_github_list_issues", "mcp_github_list_issues"),
            ("Run", "Run"),
            ("Run [in_progress]", "Run [in_progress]"),
            ("Run it?", "Run it?"),
            (
                "Run the migration before deployment?",
                "Run the migration before deployment?",
            ),
            ("Run cargo test", "Run cargo test"),
            ("Run cargo [options] test", "Run cargo [options] test"),
            ("Running: ls -la", "Running: ls -la"),
        ] {
            assert_eq!(tool_display_title(raw), expected, "title: {raw}");
        }

        let call = ToolCall::new("steps", "Run update_steps").kind(ToolKind::Other);
        let presentation = tool_call_presentation(&call);
        assert_eq!(presentation.summary, "update_steps");
        assert_eq!(presentation.source.text(), "update_steps");

        let stale = ToolCallPresentation {
            summary: "Run".into(),
            source: "Run update_steps".into(),
            source_kind: ToolSummarySourceKind::Title,
            tool_kind: ToolKind::Other,
            summary_version: 13,
            ..Default::default()
        };
        let repaired = materialized_tool_call_presentation(Some(&stale), &call);
        assert_eq!(repaired.summary, "update_steps");
        assert_eq!(repaired.source.text(), "update_steps");
        assert_eq!(repaired.summary_version, TOOL_SUMMARY_VERSION);

        let question_call =
            ToolCall::new("question", "Run the migration before deployment?").kind(ToolKind::Other);
        let question_presentation = tool_call_presentation(&question_call);
        assert_eq!(
            question_presentation.summary,
            "Run the migration before deployment?"
        );
        assert_eq!(
            question_presentation.source.text(),
            "Run the migration before deployment?"
        );
    }

    #[test]
    fn explicit_empty_raw_input_drops_a_stale_raw_summary() {
        let initial = ToolCall::new("call", "Bash")
            .kind(ToolKind::Execute)
            .raw_input(json!({"command": "python script.py"}));
        let previous = tool_call_presentation(&initial);
        let empty_input = json!({"command": null});
        let updated = update_tool_call_presentation(
            Some(&previous),
            "Running: ls -la",
            None,
            Some(&empty_input),
            None,
        );
        assert_eq!(updated.summary, "ls");
        assert_eq!(updated.source_kind, ToolSummarySourceKind::Title);

        let output = json!({"command": "cat result.txt"});
        let updated = update_tool_call_presentation(
            Some(&previous),
            "Running: ls -la",
            None,
            Some(&empty_input),
            Some(&output),
        );
        assert_eq!(updated.summary, "cat");
        assert_eq!(updated.source_kind, ToolSummarySourceKind::RawOutput);

        let output_initial = ToolCall::new("output", "Bash")
            .kind(ToolKind::Execute)
            .raw_output(json!({"command": "python result.py"}));
        let output_previous = tool_call_presentation(&output_initial);
        let empty_output = json!({"command": null});
        let updated = update_tool_call_presentation(
            Some(&output_previous),
            "Running: ls -la",
            None,
            None,
            Some(&empty_output),
        );
        assert_eq!(updated.summary, "ls");
        assert_eq!(updated.source_kind, ToolSummarySourceKind::Title);
    }

    fn rendered_tool_row(call: &ToolCall) -> String {
        let presentation = tool_call_presentation(call);
        let item = TranscriptItem {
            stable_id: "tool:golden".into(),
            position: 1,
            latest_content_event_ordinal: None,
            created_at_ms: 1,
            last_changed_at_ms: 1,
            body: TranscriptBody::Tool {
                call: serde_json::to_value(call)
                    .expect("serialize tool call")
                    .into(),
                terminal_outputs: Vec::new(),
                terminal_refs: Vec::new(),
                presentation: Some(Box::new(presentation)),
            },
        };
        transcript_item_text(&item)
    }

    fn append_tool_row(output: &mut String, label: &str, call: &ToolCall) {
        use std::fmt::Write as _;
        if !output.is_empty() {
            output.push('\n');
        }
        writeln!(output, "=== {label} (transcript row) ===").unwrap();
        output.push_str(&rendered_tool_row(call));
        output.push('\n');
    }

    #[test]
    fn golden_transcript_tool_row_summary() {
        use std::fmt::Write as _;

        let mut output = String::new();
        // Hard-won: #1416: untrusted User, PlanProposal, and System text could emit terminal controls.
        let hostile = "safe\x1b]52;c;Y2xpcGJvYXJk\x07\x1b[31mred\x1b[0m";
        for (label, body) in [
            (
                "user message",
                TranscriptBody::User {
                    content: vec![json!({"type":"text","text":hostile})],
                },
            ),
            (
                "plan proposal",
                TranscriptBody::PlanProposal {
                    proposal_id: "golden".into(),
                    plan: hostile.into(),
                },
            ),
            (
                "system message",
                TranscriptBody::System {
                    text: hostile.into(),
                },
            ),
        ] {
            let item = TranscriptItem {
                stable_id: format!("{label}:golden"),
                position: 1,
                latest_content_event_ordinal: None,
                created_at_ms: 1,
                last_changed_at_ms: 1,
                body,
            };
            writeln!(output, "=== {label} (transcript row) ===").unwrap();
            writeln!(output, "{}", transcript_item_text(&item)).unwrap();
        }
        let diff = agent_client_protocol::v1::schema::Diff::new("/workspace/new.txt", "one\ntwo\n");
        writeln!(output, "=== new file diff detail (transcript row) ===").unwrap();
        writeln!(output, "{}", format_diffstat(&diff)).unwrap();

        let terminal = |exit_code, signal: Option<&str>, truncated, text: &str| {
            let record = TerminalOutputRecord {
                terminal_id: "term-1".into(),
                output: text.into(),
                truncated,
                exit_code,
                signal: signal.map(str::to_owned),
            };
            let item = TranscriptItem {
                stable_id: "terminal:golden".into(),
                position: 1,
                latest_content_event_ordinal: None,
                created_at_ms: 1,
                last_changed_at_ms: 1,
                body: TranscriptBody::terminal_output(record),
            };
            transcript_item_text(&item)
        };
        for (label, row) in [
            ("successful terminal", terminal(Some(0), None, false, "out")),
            ("truncated terminal", terminal(Some(1), None, true, "out")),
            (
                "signal termination",
                terminal(None, Some("SIGKILL"), false, "out"),
            ),
            ("released terminal", terminal(None, None, false, "out")),
            (
                "silent signal termination",
                terminal(None, Some("SIGTERM"), false, ""),
            ),
        ] {
            writeln!(output, "\n=== {label} (transcript row) ===\n{row}").unwrap();
        }

        append_tool_row(
            &mut output,
            "shell command",
            &ToolCall::new("shell", "Terminal")
                .kind(ToolKind::Execute)
                .raw_input(json!({
                    "command": ["bash", "-lc", "cd dir && python x.py | cat"]
                })),
        );
        append_tool_row(
            &mut output,
            "ordinary argv command",
            &ToolCall::new("argv", "Execute")
                .kind(ToolKind::Execute)
                .raw_input(json!({"command": ["python", "-c", "print(1)"]})),
        );

        let update_call = ToolCall::new("shell", "Bash")
            .kind(ToolKind::Execute)
            .raw_input(json!({"command": "cargo test"}));
        let original = tool_call_presentation(&update_call);
        let mut output_update = ToolCallUpdateFields::default();
        output_update.raw_output = Some(json!({"output": "x".repeat(128 * 1024)}));
        writeln!(output, "\n=== output-only update (transcript row) ===").unwrap();
        writeln!(
            output,
            "presentation changed: {}",
            tool_call_update_changes_presentation(&update_call, &output_update)
        )
        .unwrap();
        writeln!(output, "{}", original.summary).unwrap();
        let mut status_update = ToolCallUpdateFields::default();
        status_update.status = Some(ToolCallStatus::Completed);
        writeln!(
            output,
            "status-only update changes presentation: {}",
            tool_call_update_changes_presentation(&update_call, &status_update)
        )
        .unwrap();
        let output_call = ToolCall::new("output", "Bash").kind(ToolKind::Execute);
        writeln!(
            output,
            "output-only call changes presentation: {}",
            tool_call_update_changes_presentation(&output_call, &output_update)
        )
        .unwrap();
        let changed_input = json!({"command": "cargo check"});
        let mut input_update = ToolCallUpdateFields::default();
        input_update.raw_input = Some(changed_input.clone());
        writeln!(
            output,
            "changed command presentation: {}",
            tool_call_update_changes_presentation(&update_call, &input_update)
        )
        .unwrap();
        writeln!(
            output,
            "updated row: {}",
            update_tool_call_presentation(
                Some(&original),
                "Bash",
                Some(ToolKind::Execute),
                Some(&changed_input),
                None,
            )
            .summary
        )
        .unwrap();

        for (label, command) in [
            (
                "git registered verb",
                json!({"command": ["git", "--no-pager", "status", "--short"]}),
            ),
            (
                "cargo registered verb",
                json!({"command": ["cargo", "+nightly", "test", "--package", "hel"]}),
            ),
            (
                "gh registered namespace",
                json!({"command": ["gh", "--hostname", "github.example", "pr", "list"]}),
            ),
            (
                "docker registered namespace",
                json!({"command": ["docker", "--context", "work", "compose", "up"]}),
            ),
            (
                "podman registered namespace",
                json!({"command": ["podman", "machine", "list"]}),
            ),
            (
                "uv registered namespace",
                json!({"command": ["uv", "--project", "app", "pip", "install", "ruff"]}),
            ),
            (
                "rustup registered namespace",
                json!({"command": ["rustup", "toolchain", "list"]}),
            ),
            (
                "npm registered namespace",
                json!({"command": ["npm", "--prefix", "web", "run", "build"]}),
            ),
            (
                "mj ec2 shell command",
                json!({"command": "mj --instance transcript-depth ec2 list --json"}),
            ),
            (
                "mj ec2 argv command",
                json!({"command": ["mj", "ec2", "destroy", "builder"]}),
            ),
            (
                "mj ec2 global option before action",
                json!({"command": "mj ec2 --instance transcript-depth list"}),
            ),
            (
                "mj image global options before action",
                json!({"command": ["mj", "image", "-itranscript-depth", "--no-splash", "status"]}),
            ),
            (
                "mj ui scoped global option before action",
                json!({"command": "mj ui --json show abc123"}),
            ),
            (
                "mj unknown option before action",
                json!({"command": "mj ec2 --mystery staging list"}),
            ),
            (
                "mj image shell command",
                json!({"command": "mj image build --target builder"}),
            ),
            (
                "mj ui argv command",
                json!({"command": ["mj", "-itranscript-depth", "ui", "show", "abc123"]}),
            ),
            (
                "mj doctor shell command",
                json!({"command": "mj doctor instructions --platform linux"}),
            ),
            (
                "mj group without subcommand",
                json!({"command": "mj doctor --json"}),
            ),
            (
                "mj dynamic subcommand",
                json!({"command": "mj ec2 \"$action\" builder"}),
            ),
            (
                "mj positional argument",
                json!({"command": "mj message --session abc123 'check the build'"}),
            ),
        ] {
            // Hard-won: 152a6e7b6: global options between the group and action hid the action.
            append_tool_row(
                &mut output,
                label,
                &ToolCall::new("argv", "Bash")
                    .kind(ToolKind::Execute)
                    .raw_input(command),
            );
        }

        let shell = ToolCall::new("string", "Bash")
            .kind(ToolKind::Execute)
            .raw_input(json!({"command": "git --no-pager status --short"}));
        let argv = ToolCall::new("argv", "Bash")
            .kind(ToolKind::Execute)
            .raw_input(json!({"command": ["git", "--no-pager", "status", "--short"]}));
        writeln!(
            output,
            "\n=== shell and argv invocation depth (transcript rows) ==="
        )
        .unwrap();
        writeln!(output, "shell: {}", rendered_tool_row(&shell)).unwrap();
        writeln!(output, "argv: {}", rendered_tool_row(&argv)).unwrap();

        for (label, command) in [
            ("sudo wrapper", "sudo -n git status"),
            ("env wrapper", "env FOO=bar git status"),
            ("command wrapper", "command git status"),
        ] {
            append_tool_row(
                &mut output,
                label,
                &ToolCall::new("wrapper", "Bash")
                    .kind(ToolKind::Execute)
                    .raw_input(json!({"command": command})),
            );
        }

        for (label, command) in [
            (
                "unlisted build tool",
                json!({"command": ["mytool", "build", "src"]}),
            ),
            (
                "unlisted script",
                json!({"command": ["mytool", "./script.sh"]}),
            ),
            ("python script", json!({"command": ["python", "script.py"]})),
            (
                "gh API namespace",
                json!({"command": ["gh", "api", "graphql"]}),
            ),
            (
                "docker run namespace",
                json!({"command": ["docker", "run", "ubuntu"]}),
            ),
            (
                "registered future git verb",
                json!({"command": ["git", "future-verb"]}),
            ),
            (
                "absolute git with attached directory",
                json!({"command": ["/usr/bin/git", "-Crepo", "status"]}),
            ),
            (
                "git short global option",
                json!({"command": ["git", "-c", "core.pager=cat", "status"]}),
            ),
            (
                "gh attached repository option",
                json!({"command": ["gh", "-Rorg/repo", "pr", "list"]}),
            ),
            (
                "cargo color option",
                json!({"command": ["cargo", "--color=always", "test"]}),
            ),
            (
                "cargo config option",
                json!({"command": ["cargo", "--config", "build.jobs=2", "test"]}),
            ),
        ] {
            append_tool_row(
                &mut output,
                label,
                &ToolCall::new("argv", "Bash")
                    .kind(ToolKind::Execute)
                    .raw_input(command),
            );
        }

        for command in [
            vec!["nice", "-n", "10", "python3", "script.py"],
            vec!["nice", "--adjustment", "10", "python3", "script.py"],
            vec!["nice", "--adjustment=10", "python3", "script.py"],
            vec!["nice", "-10", "python3", "script.py"],
            vec!["nice", "-n10", "python3", "script.py"],
            vec!["nice", "--", "python3", "script.py"],
        ] {
            append_tool_row(
                &mut output,
                "nice command options",
                &ToolCall::new("nice", "Bash")
                    .kind(ToolKind::Execute)
                    .raw_input(json!({"command": command})),
            );
        }
        append_tool_row(
            &mut output,
            "nice shell command",
            &ToolCall::new("nice-shell", "Bash")
                .kind(ToolKind::Execute)
                .raw_input(json!({"command": "nice -n 10 python3 script.py"})),
        );
        for (label, command) in [
            ("timeout shell command", json!("timeout git status")),
            (
                "timeout argv command",
                json!(["timeout", "30s", "git", "-C", "repo", "worktree", "list"]),
            ),
            (
                "timeout command options",
                json!([
                    "timeout",
                    "--foreground",
                    "--preserve-status",
                    "--verbose",
                    "--signal",
                    "TERM",
                    "--kill-after=5s",
                    "1.5m",
                    "git",
                    "status"
                ]),
            ),
            (
                "timeout attached short options",
                json!("timeout -sTERM -k5s -- 30 git status"),
            ),
            (
                "nested command wrappers",
                json!("nice -n 10 timeout 5m nice -- cargo +nightly test -q"),
            ),
            (
                "recursive script runner",
                json!("uv run /usr/bin/timeout 5m git status"),
            ),
            (
                "wrapped shell command",
                json!("timeout 1h /bin/bash -lc 'git status && cargo test'"),
            ),
            (
                "timeout in a pipeline",
                json!("timeout 10 git status | cat && timeout 2m gh pr list"),
            ),
            (
                "timeout unknown option",
                json!("nice timeout --mystery 10 git status"),
            ),
            (
                "timeout dynamic duration",
                json!("timeout \"$duration\" git status"),
            ),
            (
                "timeout dynamic command",
                json!("timeout 30 \"$command\" status"),
            ),
            ("wrapped dynamic verb", json!("timeout 30 git \"$verb\"")),
            ("timeout without command", json!(["timeout", "30"])),
            (
                "script name is not an invocation",
                json!("timeout 30 npm run git status"),
            ),
            (
                "ordinary command arguments are not invocations",
                json!("timeout 30 python git status"),
            ),
            (
                "ssh remote command",
                json!("ssh builder git status --short"),
            ),
            (
                "ssh remote argv",
                json!(["ssh", "builder", "git", "-C", "repo", "worktree", "list"]),
            ),
            (
                "ssh quoted remote script",
                json!("ssh builder 'cd repo && git status | cat'"),
            ),
            (
                "ssh quoted remote argv script",
                json!(["ssh", "builder", "git status && cargo test -q"]),
            ),
            (
                "ssh connection options",
                json!(
                    "/usr/bin/ssh -vvT -p 2222 -o BatchMode=yes -i /keys/build builder git status"
                ),
            ),
            (
                "ssh attached options after destination",
                json!("ssh builder -Tp2222 -oBatchMode=yes -- uv run pytest -q"),
            ),
            (
                "ssh wrapped remote shell",
                json!("timeout 30 ssh -- builder 'bash -lc \"git status && cargo test\"'"),
            ),
            ("ssh without remote command", json!("ssh builder")),
            ("ssh dynamic destination", json!("ssh \"$host\" git status")),
            (
                "ssh dynamic remote script",
                json!("ssh builder \"cd $dir && git status\""),
            ),
            (
                "ssh dynamic remote command",
                json!("ssh builder \"$script\""),
            ),
            (
                "ssh unknown connection option",
                json!("ssh --mystery value builder git status"),
            ),
            (
                "ssh unknown option after destination",
                json!("ssh builder --mystery value git status"),
            ),
            ("ssh without destination", json!(["ssh", "-p", "2222"])),
            (
                "ssh nesting budget",
                json!(format!("{}git status", "ssh builder ".repeat(2_000))),
            ),
        ] {
            append_tool_row(
                &mut output,
                label,
                &ToolCall::new("recursive", "Bash")
                    .kind(ToolKind::Execute)
                    .raw_input(json!({"command": command})),
            );
        }
        for (label, command, summary, summary_version) in [
            (
                "cached wrapper summary",
                "nice -n 10 timeout 30 git status",
                "nice timeout",
                4,
            ),
            ("cached ssh summary", "ssh builder 'git status'", "ssh", 5),
            ("cached mj ec2 summary", "mj ec2 tune builder", "mj ec2", 11),
        ] {
            let cached = ToolCall::new("cached-wrapper", "Bash")
                .kind(ToolKind::Execute)
                .raw_input(json!({"command": command}));
            let item = TranscriptItem {
                stable_id: "tool:cached-wrapper".into(),
                position: 1,
                latest_content_event_ordinal: None,
                created_at_ms: 1,
                last_changed_at_ms: 1,
                body: TranscriptBody::Tool {
                    call: serde_json::to_value(&cached)
                        .expect("serialize tool call")
                        .into(),
                    terminal_outputs: Vec::new(),
                    terminal_refs: Vec::new(),
                    presentation: Some(Box::new(ToolCallPresentation {
                        summary: summary.into(),
                        summary_version,
                        ..tool_call_presentation(&cached)
                    })),
                },
            };
            writeln!(
                output,
                "\n=== {label} (transcript row) ===\n{}",
                transcript_item_text(&item)
            )
            .unwrap();
        }
        append_tool_row(
            &mut output,
            "non-execute tool title",
            &ToolCall::new("read", "Read src/lib.rs").kind(ToolKind::Read),
        );

        mj_core::golden::assert_golden(
            env!("CARGO_MANIFEST_DIR"),
            "transcript-tool-row-summary",
            &output,
        );
    }
}
