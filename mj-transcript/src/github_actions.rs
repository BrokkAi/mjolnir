//! Detect GitHub writes in completed tool calls.
use agent_client_protocol::v1::schema::{ToolCall, ToolCallStatus};
use mj_core::github_reference::{GithubUrlAnchor, github_url_anchors};
use mj_core::transcript::TerminalOutputRecord;
use serde_json::Value;
use tree_sitter::{Node, Parser};

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum GithubActionKind {
    Create,
    Comment,
}
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct DetectedGithubAction {
    pub owner: String,
    pub repo: String,
    pub number: u64,
    pub kind: GithubActionKind,
    pub github_event_id: Option<i64>,
}
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct OpaqueGithubUrlCandidate {
    pub owner: String,
    pub repo: String,
    pub number: u64,
}
#[derive(Debug, Default, Clone, PartialEq, Eq)]
pub struct ToolGithubActions {
    pub actions: Vec<DetectedGithubAction>,
    pub opaque_candidates: Vec<OpaqueGithubUrlCandidate>,
}

type Repo = (String, String);
type Item = (String, String, u64);

fn repo(text: &str) -> Option<Repo> {
    let (owner, repo) = text.split_once('/')?;
    if owner.is_empty() || repo.is_empty() || repo.contains('/') {
        return None;
    }
    Some((owner.to_ascii_lowercase(), repo.to_ascii_lowercase()))
}
fn item(owner: &str, repo: &str, number: u64) -> Item {
    (
        owner.to_ascii_lowercase(),
        repo.to_ascii_lowercase(),
        number,
    )
}
fn anchor_id(anchor: Option<GithubUrlAnchor>) -> Option<i64> {
    match anchor {
        Some(
            GithubUrlAnchor::IssueComment(id)
            | GithubUrlAnchor::PullRequestReview(id)
            | GithubUrlAnchor::ReviewComment(id),
        ) => Some(id),
        None => None,
    }
}
fn urls(text: &str) -> Vec<(Item, Option<i64>)> {
    github_url_anchors(text)
        .into_iter()
        .filter_map(|(r, anchor)| {
            Some((
                item(r.owner.as_deref()?, r.repo.as_deref()?, r.number),
                anchor_id(anchor),
            ))
        })
        .collect()
}
fn add(result: &mut ToolGithubActions, item: Item, kind: GithubActionKind, event_id: Option<i64>) {
    if let Some(existing) = result.actions.iter_mut().find(|a| {
        (a.owner.as_str(), a.repo.as_str(), a.number) == (item.0.as_str(), item.1.as_str(), item.2)
    }) {
        if kind == GithubActionKind::Create {
            existing.kind = kind;
        }
        if existing.github_event_id.is_none() {
            existing.github_event_id = event_id;
        }
    } else {
        result.actions.push(DetectedGithubAction {
            owner: item.0,
            repo: item.1,
            number: item.2,
            kind,
            github_event_id: event_id,
        });
    }
}

// Walk simple commands, including scripts passed to an interpreter inside a list.
fn shell_commands(source: &str, out: &mut Vec<Vec<String>>) {
    let mut parser = Parser::new();
    if parser
        .set_language(&tree_sitter_bash::LANGUAGE.into())
        .is_err()
    {
        return;
    }
    if let Some(tree) = parser.parse(source, None) {
        walk(tree.root_node(), source, out);
    }
}
fn walk(node: Node<'_>, source: &str, out: &mut Vec<Vec<String>>) {
    if node.kind() == "command" {
        let mut cursor = node.walk();
        let words = node
            .named_children(&mut cursor)
            .filter_map(|child| {
                if child.kind() == "variable_assignment" {
                    Some(source[child.byte_range()].to_owned())
                } else if child.kind() == "command_name" {
                    child
                        .named_child(0)
                        .and_then(|n| crate::transcript::shell_literal_text(n, source))
                } else if child.kind() == "number" {
                    // Bash's grammar tokenizes bare numeric arguments separately
                    // from words; they are literal shell arguments too.
                    Some(source[child.byte_range()].to_owned())
                } else {
                    crate::transcript::shell_literal_text(child, source)
                }
            })
            .collect::<Vec<_>>();
        if !words.is_empty() {
            out.push(words);
        }
        return;
    }
    let mut cursor = node.walk();
    for child in node.named_children(&mut cursor) {
        walk(child, source, out);
    }
}
fn input_commands(call: &ToolCall) -> Vec<Vec<String>> {
    let input = call.raw_input.as_ref();
    let command = input
        .and_then(|v| {
            v.get("command")
                .or_else(|| v.get("cmd"))
                .or_else(|| v.get("CommandLine"))
        })
        .or_else(|| call.raw_output.as_ref().and_then(|v| v.get("command")));
    let mut commands = Vec::new();
    match command {
        Some(Value::Array(argv)) => {
            if let Some(words) = argv
                .iter()
                .map(Value::as_str)
                .map(|s| s.map(str::to_owned))
                .collect::<Option<Vec<_>>>()
            {
                commands.push(words);
            }
        }
        Some(Value::String(s)) => shell_commands(s, &mut commands),
        _ => shell_commands(&call.title, &mut commands),
    }
    commands
}
fn method(args: &[String], gh: bool) -> bool {
    let mut explicit = None;
    let mut data = false;
    for (i, arg) in args.iter().enumerate() {
        if matches!(arg.as_str(), "-X" | "--method" | "--request") {
            explicit = args.get(i + 1).map(|s| s.to_ascii_uppercase());
        } else if let Some(value) = arg
            .strip_prefix("--method=")
            .or_else(|| arg.strip_prefix("--request="))
        {
            explicit = Some(value.to_ascii_uppercase());
        } else if arg.starts_with("-X") && arg.len() > 2 {
            explicit = Some(arg[2..].to_ascii_uppercase());
        }
        if if gh {
            matches!(
                arg.as_str(),
                "-f" | "-F" | "--field" | "--raw-field" | "--input"
            ) || arg.starts_with("--field=")
                || arg.starts_with("--raw-field=")
                || arg.starts_with("--input=")
                || (arg.starts_with("-f") || arg.starts_with("-F")) && arg.len() > 2
        } else {
            matches!(
                arg.as_str(),
                "-d" | "--data" | "--data-raw" | "--data-binary" | "--data-urlencode" | "--json"
            ) || arg.starts_with("--data=")
                || arg.starts_with("--json=")
                || arg.starts_with("-d") && arg.len() > 2
        } {
            data = true;
        }
    }
    match explicit.as_deref() {
        Some("POST") => true,
        Some(_) => false,
        None => data,
    }
}
fn explicit_non_read_method(args: &[String]) -> bool {
    for (i, arg) in args.iter().enumerate() {
        let value = if matches!(arg.as_str(), "-X" | "--method" | "--request") {
            args.get(i + 1).map(String::as_str)
        } else {
            arg.strip_prefix("--method=")
                .or_else(|| arg.strip_prefix("--request="))
                .or_else(|| arg.strip_prefix("-X").filter(|s| !s.is_empty()))
        };
        if let Some(value) = value {
            return !value.eq_ignore_ascii_case("GET") && !value.eq_ignore_ascii_case("HEAD");
        }
    }
    false
}

fn select_repo(args: &[String], env_repo: Option<Repo>, default: Option<&Repo>) -> Option<Repo> {
    for (i, arg) in args.iter().enumerate() {
        if matches!(arg.as_str(), "-R" | "--repo") {
            return args.get(i + 1).and_then(|s| repo(s));
        }
        if let Some(value) = arg
            .strip_prefix("--repo=")
            .or_else(|| arg.strip_prefix("-R").filter(|s| !s.is_empty()))
        {
            return repo(value);
        }
    }
    env_repo.or_else(|| default.cloned())
}
fn endpoint(
    args: &[String],
    fallback: Option<&Repo>,
) -> Option<(GithubActionKind, Option<Item>, Option<Repo>)> {
    for arg in args {
        let path = arg
            .strip_prefix("https://api.github.com/")
            .unwrap_or(arg)
            .trim_start_matches('/')
            .split('?')
            .next()?;
        let parts = path.split('/').collect::<Vec<_>>();
        if parts.len() < 4 || parts[0] != "repos" || !matches!(parts[3], "issues" | "pulls") {
            continue;
        }
        let placeholder = |s: &str| matches!(s, ":owner" | ":repo" | "{owner}" | "{repo}");
        let resolved = if placeholder(parts[1]) || placeholder(parts[2]) {
            fallback.cloned()
        } else {
            repo(&format!("{}/{}", parts[1], parts[2]))
        };
        if parts.len() == 4 {
            return Some((GithubActionKind::Create, None, resolved));
        }
        if parts.len() >= 6 && matches!(parts[5], "comments" | "reviews") {
            let target = resolved
                .as_ref()
                .and_then(|r| parts[4].parse().ok().map(|n| item(&r.0, &r.1, n)));
            return Some((GithubActionKind::Comment, target, resolved));
        }
    }
    None
}
fn output_number(output: Option<&Value>, texts: &[String]) -> Option<u64> {
    output
        .and_then(|v| v.get("number"))
        .and_then(Value::as_u64)
        .or_else(|| {
            texts
                .iter()
                .filter_map(|s| serde_json::from_str::<Value>(s).ok())
                .find_map(|v| v.get("number").and_then(Value::as_u64))
        })
}
fn output_id(output: Option<&Value>, texts: &[String]) -> Option<i64> {
    output
        .and_then(|v| v.get("id"))
        .and_then(Value::as_i64)
        .or_else(|| {
            texts
                .iter()
                .filter_map(|s| serde_json::from_str::<Value>(s).ok())
                .find_map(|v| v.get("id").and_then(Value::as_i64))
        })
}
fn input_target(input: Option<&Value>) -> Option<Item> {
    let v = input?;
    Some(item(
        v.get("owner")?.as_str()?,
        v.get("repo")?.as_str()?,
        ["issue_number", "pull_number", "number"]
            .iter()
            .find_map(|key| v.get(key).and_then(Value::as_u64))?,
    ))
}
fn input_repo(input: Option<&Value>) -> Option<Repo> {
    let v = input?;
    repo(&format!(
        "{}/{}",
        v.get("owner")?.as_str()?,
        v.get("repo")?.as_str()?
    ))
}
fn mcp_kind(name: &str) -> Option<GithubActionKind> {
    let name = name.rsplit("__").next()?;
    match name {
        "create_issue" | "create_pull_request" => Some(GithubActionKind::Create),
        "add_issue_comment"
        | "create_issue_comment"
        | "create_pull_request_review"
        | "add_pull_request_review_comment"
        | "add_comment_to_pending_review"
        | "create_and_submit_pull_request_review" => Some(GithubActionKind::Comment),
        _ => None,
    }
}
fn mcp_read(name: &str) -> bool {
    let name = name.rsplit("__").next().unwrap_or(name);
    ["get_", "list_", "search_"]
        .iter()
        .any(|prefix| name.starts_with(prefix))
}

struct Scan<'a> {
    output_urls: Vec<(Item, Option<i64>)>,
    output: Option<&'a Value>,
    texts: Vec<String>,
    default: Option<Repo>,
    result: ToolGithubActions,
    opaque: bool,
}
impl Scan<'_> {
    fn record(
        &mut self,
        kind: GithubActionKind,
        target: Option<Item>,
        fallback_repo: Option<Repo>,
    ) {
        let id = output_id(self.output, &self.texts);
        if !self.output_urls.is_empty() {
            for (target, anchor) in self.output_urls.clone() {
                add(
                    &mut self.result,
                    target,
                    kind,
                    if kind == GithubActionKind::Comment {
                        anchor.or(id)
                    } else {
                        None
                    },
                );
            }
        } else if let Some(target) = target.or_else(|| {
            let (owner, repo) = fallback_repo?;
            Some((owner, repo, output_number(self.output, &self.texts)?))
        }) {
            add(
                &mut self.result,
                target,
                kind,
                if kind == GithubActionKind::Comment {
                    id
                } else {
                    None
                },
            );
        }
    }
    fn command(&mut self, words: &[String], inherited: Option<Repo>) {
        let mut i = 0;
        let mut env = inherited;
        while let Some(word) = words.get(i) {
            if word == "env" {
                i += 1;
                continue;
            }
            if let Some((key, value)) = word.split_once('=') {
                if key == "GH_REPO" {
                    env = repo(value);
                }
                i += 1;
            } else {
                break;
            }
        }
        let Some(executable) = words.get(i) else {
            return;
        };
        let name = executable.rsplit('/').next().unwrap_or(executable);
        let args = &words[i + 1..];
        if matches!(name, "sh" | "bash" | "dash" | "zsh") {
            if let Some(index) = args.iter().position(|a| {
                a == "--command"
                    || a.starts_with('-') && !a.starts_with("--") && a[1..].contains('c')
            }) && let Some(script) = args.get(index + 1)
            {
                let mut commands = Vec::new();
                shell_commands(script, &mut commands);
                for command in commands {
                    self.command(&command, env.clone());
                }
                return;
            }
            self.opaque = true;
            return;
        }
        if matches!(
            name,
            "cd" | "export" | "echo" | "printf" | "true" | "pwd" | "test" | "["
        ) {
            return;
        }
        if matches!(
            name,
            "git" | "rg" | "grep" | "cat" | "head" | "tail" | "ls" | "find" | "sed" | "awk" | "jq"
        ) {
            return;
        }
        if name == "gh" {
            let selected = select_repo(args, env, self.default.as_ref());
            let first = args.first().map(String::as_str).unwrap_or("");
            let second = args.get(1).map(String::as_str).unwrap_or("");
            if matches!(first, "pr" | "issue") && matches!(second, "create" | "comment" | "review")
            {
                if args.iter().any(|arg| {
                    matches!(arg.as_str(), "--web" | "-w" | "--help" | "-h")
                        || second == "create" && arg == "--dry-run"
                }) {
                    return;
                }
                let kind = if second == "create" {
                    GithubActionKind::Create
                } else {
                    GithubActionKind::Comment
                };
                let target = args[2..]
                    .iter()
                    .find_map(|arg| urls(arg).into_iter().next().map(|u| u.0))
                    .or_else(|| {
                        // Options take values; never mistake a body, repo or other option value for a positional number.
                        let mut j = 2;
                        while j < args.len() {
                            let arg = &args[j];
                            if arg.starts_with('-') {
                                let takes_value = matches!(
                                    arg.as_str(),
                                    "-R" | "--repo"
                                        | "-b"
                                        | "--body"
                                        | "-F"
                                        | "--body-file"
                                        | "--title"
                                        | "-t"
                                );
                                j += if takes_value { 2 } else { 1 };
                                continue;
                            }
                            if let (Ok(n), Some((owner, repo))) = (arg.parse(), selected.as_ref()) {
                                return Some(item(owner, repo, n));
                            }
                            j += 1;
                        }
                        None
                    });
                self.record(
                    kind,
                    if kind == GithubActionKind::Create {
                        None
                    } else {
                        target
                    },
                    selected,
                );
                return;
            }
            if first == "api" {
                if !method(&args[1..], true) {
                    self.opaque |= explicit_non_read_method(&args[1..]);
                    return;
                }
                let graph = args
                    .iter()
                    .any(|s| s == "graphql" || s.ends_with("/graphql"));
                if graph {
                    let joined = args.join(" ");
                    let kind =
                        if joined.contains("createIssue") || joined.contains("createPullRequest") {
                            Some(GithubActionKind::Create)
                        } else if joined.contains("addComment")
                            || joined.contains("addPullRequestReview")
                        {
                            Some(GithubActionKind::Comment)
                        } else {
                            None
                        };
                    if let Some(kind) = kind {
                        self.record(kind, None, selected);
                    } else {
                        self.opaque = true;
                    }
                } else if let Some((kind, target, endpoint_repo)) =
                    endpoint(args, selected.as_ref())
                {
                    self.record(kind, target, endpoint_repo);
                } else {
                    self.opaque = true;
                }
                return;
            }
            if matches!(
                (first, second),
                (
                    "pr",
                    "view" | "list" | "diff" | "checks" | "status" | "checkout"
                ) | ("issue", "view" | "list" | "status")
                    | ("repo", "view" | "list")
                    | ("release", "view" | "list")
            ) || matches!(first, "search" | "run" | "workflow")
            {
                return;
            }
            self.opaque = true;
            return;
        }
        if name == "curl" {
            if !method(args, false) {
                self.opaque |= explicit_non_read_method(args);
                return;
            }
            if let Some((kind, target, endpoint_repo)) = endpoint(args, self.default.as_ref()) {
                self.record(kind, target, endpoint_repo);
            } else {
                self.opaque = true;
            }
            return;
        }
        self.opaque = true;
    }
}

pub fn extract_github_tool_actions(
    call: &ToolCall,
    terminal_outputs: &[TerminalOutputRecord],
    default_repo: Option<(&str, &str)>,
) -> ToolGithubActions {
    if !matches!(call.status, ToolCallStatus::Completed)
        || terminal_outputs
            .iter()
            .any(|r| r.exit_code.is_some_and(|code| code != 0))
    {
        return ToolGithubActions::default();
    }
    let mut texts = crate::transcript::tool_content_details(
        &call.content,
        terminal_outputs,
        call.raw_output.as_ref(),
        crate::transcript::tool_status(&call.status),
    );
    if let Some(output) = &call.raw_output {
        texts.push(output.to_string());
    }
    let output_urls = texts.iter().flat_map(|text| urls(text)).collect();
    let mut scan = Scan {
        output_urls,
        output: call.raw_output.as_ref(),
        texts,
        default: default_repo
            .map(|(owner, repo)| (owner.to_ascii_lowercase(), repo.to_ascii_lowercase())),
        result: ToolGithubActions::default(),
        opaque: false,
    };
    let tool_name = call.name.as_deref().unwrap_or(&call.title);
    if let Some(kind) = mcp_kind(tool_name).or_else(|| mcp_kind(&call.title)) {
        scan.record(
            kind,
            input_target(call.raw_input.as_ref()),
            input_repo(call.raw_input.as_ref()).or_else(|| scan.default.clone()),
        );
    } else if !mcp_read(tool_name) {
        let commands = input_commands(call);
        if commands.is_empty() {
            scan.opaque = true;
        }
        for command in commands {
            scan.command(&command, None);
        }
    }
    if scan.opaque {
        for ((owner, repo, number), _) in scan.output_urls {
            let candidate = OpaqueGithubUrlCandidate {
                owner,
                repo,
                number,
            };
            if !scan.result.actions.iter().any(|a| {
                a.owner == candidate.owner
                    && a.repo == candidate.repo
                    && a.number == candidate.number
            }) && !scan.result.opaque_candidates.contains(&candidate)
            {
                scan.result.opaque_candidates.push(candidate);
            }
        }
    }
    scan.result
}

#[cfg(test)]
mod tests {
    use super::*;
    use serde_json::json;

    fn run(command: &str, output: Value) -> ToolGithubActions {
        let call = ToolCall::new("test", "shell")
            .status(ToolCallStatus::Completed)
            .raw_input(json!({"command": command}))
            .raw_output(output);
        extract_github_tool_actions(&call, &[], Some(("Default", "Repo")))
    }
    fn action(
        kind: GithubActionKind,
        owner: &str,
        repo: &str,
        number: u64,
        id: Option<i64>,
    ) -> DetectedGithubAction {
        DetectedGithubAction {
            kind,
            owner: owner.into(),
            repo: repo.into(),
            number,
            github_event_id: id,
        }
    }
    #[test]
    fn creates_comments_and_reviews_from_shell_commands() {
        for command in [
            "gh pr create",
            "gh issue create",
            "bash -lc 'cd /tmp && GH_REPO=O/R /usr/bin/gh pr create'",
            "gh api -X POST repos/o/r/issues",
            "curl -d '{}' https://api.github.com/repos/o/r/pulls",
        ] {
            let got = run(command, json!({"output":"https://github.com/O/R/pull/12"}));
            assert_eq!(
                got.actions,
                vec![action(GithubActionKind::Create, "o", "r", 12, None)],
                "{command}"
            );
        }
        for command in [
            "gh pr comment 12 -R o/r -b hello",
            "gh issue comment 12 -R o/r",
            "gh pr review 12 -R o/r",
            "gh api -f body=hi repos/o/r/issues/12/comments",
            "curl --json '{}' https://api.github.com/repos/o/r/pulls/12/reviews",
        ] {
            let got = run(command, json!({"id": 99}));
            assert_eq!(
                got.actions,
                vec![action(GithubActionKind::Comment, "o", "r", 12, Some(99))],
                "{command}"
            );
        }
        assert_eq!(
            run("gh pr review 7", json!({})).actions,
            vec![action(
                GithubActionKind::Comment,
                "default",
                "repo",
                7,
                None
            )]
        );
        assert_eq!(
            run(
                "gh pr comment",
                json!({"output":"https://github.com/o/r/pull/9#issuecomment-123"})
            )
            .actions,
            vec![action(GithubActionKind::Comment, "o", "r", 9, Some(123))]
        );
    }
    #[test]
    fn endpoints_graphql_and_json_fallback() {
        assert_eq!(
            run(
                "gh api -X POST 'repos/{owner}/{repo}/issues'",
                json!({"number": 14})
            )
            .actions,
            vec![action(
                GithubActionKind::Create,
                "default",
                "repo",
                14,
                None
            )]
        );
        assert_eq!(
            run(
                "gh api -X POST repos/:owner/:repo/pulls/7/comments/9/replies",
                json!({"id": 18})
            )
            .actions,
            vec![action(
                GithubActionKind::Comment,
                "default",
                "repo",
                7,
                Some(18)
            )]
        );
        assert_eq!(run("gh api graphql -f query='mutation { createIssue(input: {}) { issue { number } } }'", json!({"url":"https://github.com/o/r/issues/3"})).actions, vec![action(GithubActionKind::Create, "o", "r", 3, None)]);
        assert_eq!(
            run(
                "gh api graphql -f query='mutation { addPullRequestReview(input: {}) { id } }'",
                json!({"url":"https://github.com/o/r/pull/8#pullrequestreview-33"})
            )
            .actions,
            vec![action(GithubActionKind::Comment, "o", "r", 8, Some(33))]
        );
    }
    #[test]
    fn mcp_names_and_input_fallback() {
        for (name, kind) in [
            ("mcp__github__create_issue", GithubActionKind::Create),
            ("github__create_pull_request", GithubActionKind::Create),
            ("github__add_issue_comment", GithubActionKind::Comment),
            (
                "github__create_pull_request_review",
                GithubActionKind::Comment,
            ),
            (
                "github__add_pull_request_review_comment",
                GithubActionKind::Comment,
            ),
            (
                "github__add_comment_to_pending_review",
                GithubActionKind::Comment,
            ),
            (
                "github__create_and_submit_pull_request_review",
                GithubActionKind::Comment,
            ),
            ("github__create_issue_comment", GithubActionKind::Comment),
        ] {
            let call = ToolCall::new("test", "mcp")
                .name(name.to_owned())
                .status(ToolCallStatus::Completed)
                .raw_input(json!({"owner":"O", "repo":"R", "number": 12}))
                .raw_output(json!({"number":12,"id":55}));
            assert_eq!(
                extract_github_tool_actions(&call, &[], None).actions,
                vec![action(
                    kind,
                    "o",
                    "r",
                    12,
                    if kind == GithubActionKind::Comment {
                        Some(55)
                    } else {
                        None
                    }
                )],
                "{name}"
            );
        }
    }
    // Hard-won: projected numeric arguments were dropped by the Bash AST reader.
    #[test]
    fn projected_empty_output_keeps_numeric_comment_targets() {
        for command in [
            "gh issue comment 77 -R acme/backend --body hello",
            "gh pr comment 77 -R acme/backend --body hello",
            "gh pr review 77 -R acme/backend --approve",
            "gh api -X POST repos/acme/backend/issues/77/comments",
            "curl -X POST https://api.github.com/repos/acme/backend/pulls/77/reviews",
        ] {
            let call: ToolCall = serde_json::from_value(json!({
                "toolCallId": "call-1", "title": "Run command", "kind": "execute",
                "status": "completed", "content": [], "rawInput": {"command": command}
            }))
            .unwrap();
            assert_eq!(
                extract_github_tool_actions(&call, &[], None).actions,
                vec![action(
                    GithubActionKind::Comment,
                    "acme",
                    "backend",
                    77,
                    None
                )],
                "{command}"
            );
        }
        let call = ToolCall::new("title-only", "gh pr review 77 -R acme/backend")
            .status(ToolCallStatus::Completed);
        assert_eq!(
            extract_github_tool_actions(&call, &[], None).actions,
            vec![action(
                GithubActionKind::Comment,
                "acme",
                "backend",
                77,
                None
            )]
        );
    }

    #[test]
    fn argv_terminal_exit_and_compound_deduplication() {
        let call = ToolCall::new("test", "shell")
            .status(ToolCallStatus::Completed)
            .raw_input(json!({"command": ["bash", "-lc", "cd /tmp && GH_REPO=O/R gh pr review 8"]}))
            .raw_output(json!({}));
        assert_eq!(
            extract_github_tool_actions(&call, &[], None).actions,
            vec![action(GithubActionKind::Comment, "o", "r", 8, None)]
        );
        let terminal = TerminalOutputRecord {
            terminal_id: "one".into(),
            output: "".into(),
            truncated: false,
            exit_code: Some(1),
            signal: None,
        };
        assert_eq!(
            extract_github_tool_actions(&call, &[terminal], None),
            ToolGithubActions::default()
        );
        let result = run(
            "gh pr comment 8 -R o/r; gh pr create -R o/r",
            json!({"output": "https://github.com/o/r/pull/8#issuecomment-22"}),
        );
        assert_eq!(
            result.actions,
            vec![action(GithubActionKind::Create, "o", "r", 8, Some(22))]
        );
        let call = ToolCall::new("test", "mcp")
            .name("github__get_issue".to_owned())
            .status(ToolCallStatus::Completed)
            .raw_output(json!({"url":"https://github.com/o/r/issues/8"}));
        assert_eq!(
            extract_github_tool_actions(&call, &[], None),
            ToolGithubActions::default()
        );
    }

    #[test]
    fn failures_read_only_and_opaque_outputs() {
        let url = json!({"output":"https://github.com/o/r/issues/5"});
        for command in [
            "gh pr create --dry-run",
            "gh issue create --help",
            "gh pr comment --web",
            "gh pr view 5",
            "gh issue list",
            "gh api repos/o/r/issues/5",
            "curl https://api.github.com/repos/o/r/issues/5",
            "git status",
            "jq .",
        ] {
            assert_eq!(
                run(command, url.clone()),
                ToolGithubActions::default(),
                "{command}"
            );
        }
        let got = run("custom-script", url.clone());
        assert_eq!(
            got.opaque_candidates,
            vec![OpaqueGithubUrlCandidate {
                owner: "o".into(),
                repo: "r".into(),
                number: 5
            }]
        );
        for status in [
            ToolCallStatus::Pending,
            ToolCallStatus::InProgress,
            ToolCallStatus::Failed,
        ] {
            let call = ToolCall::new("test", "shell")
                .status(status)
                .raw_input(json!({"command":"gh pr create"}))
                .raw_output(url.clone());
            assert_eq!(
                extract_github_tool_actions(&call, &[], None),
                ToolGithubActions::default()
            );
        }
    }
}
