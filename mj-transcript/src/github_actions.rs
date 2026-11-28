//! Detect GitHub writes in completed tool calls.
use agent_client_protocol::v1::schema::{ToolCall, ToolCallStatus};
use mj_core::github_item::{GithubEventKind, GithubItemKind};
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
    pub github_event_kind: Option<GithubEventKind>,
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
type Event = (GithubEventKind, i64);
type Url = (Item, Option<Event>, GithubItemKind);

#[derive(Clone)]
enum Target {
    Explicit(Item),
    InferredRepo(Item),
}

fn urls(text: &str) -> Vec<Url> {
    github_url_anchors(text)
        .into_iter()
        .filter_map(|(r, anchor)| {
            let event = anchor.map(|anchor| match anchor {
                GithubUrlAnchor::IssueComment(id) => (GithubEventKind::Comment, id),
                GithubUrlAnchor::PullRequestReview(id) => (GithubEventKind::Review, id),
                GithubUrlAnchor::ReviewComment(id) => (GithubEventKind::ReviewComment, id),
            });
            Some((
                item(r.owner.as_deref()?, r.repo.as_deref()?, r.number),
                event,
                if r.text.to_ascii_lowercase().contains("/issues/") {
                    GithubItemKind::Issue
                } else {
                    GithubItemKind::PullRequest
                },
            ))
        })
        .collect()
}

fn output_authoritative_urls(output: Option<&Value>, texts: &[String]) -> Vec<Url> {
    fn graphql(value: &Value, found: &mut Vec<Url>) {
        match value {
            Value::Object(map) => {
                for (key, value) in map {
                    if matches!(key.as_str(), "body" | "bodyText" | "bodyHTML" | "title") {
                        continue;
                    }
                    if matches!(key.as_str(), "html_url" | "url") {
                        if let Some(s) = value.as_str() {
                            found.extend(urls(s));
                        }
                    } else {
                        graphql(value, found);
                    }
                }
            }
            Value::Array(values) => {
                for value in values {
                    graphql(value, found);
                }
            }
            _ => {}
        }
    }
    fn collect(value: &Value, found: &mut Vec<Url>) {
        if let Value::Object(map) = value {
            for key in ["html_url", "issue_url", "pull_request_url", "url"] {
                if let Some(s) = map.get(key).and_then(Value::as_str) {
                    found.extend(urls(s));
                }
            }
            if let Some(data) = map.get("data") {
                graphql(data, found);
            }
        }
    }
    let mut found = Vec::new();
    if let Some(value) = output {
        collect(value, &mut found);
    }
    for value in texts
        .iter()
        .filter_map(|s| serde_json::from_str::<Value>(s).ok())
    {
        collect(&value, &mut found);
    }
    found
}

fn output_standalone_urls(texts: &[String]) -> Vec<Url> {
    texts
        .iter()
        .filter(|s| serde_json::from_str::<Value>(s).is_err())
        .flat_map(|s| s.lines())
        .map(str::trim)
        .filter(|s| {
            s.starts_with("https://github.com/") || s.starts_with("https://api.github.com/")
        })
        .flat_map(urls)
        .collect()
}

fn add(result: &mut ToolGithubActions, item: Item, kind: GithubActionKind, event: Option<Event>) {
    if let Some(existing) = result.actions.iter_mut().find(|a| {
        (a.owner.as_str(), a.repo.as_str(), a.number) == (item.0.as_str(), item.1.as_str(), item.2)
    }) {
        if kind == GithubActionKind::Create {
            existing.kind = kind;
            existing.github_event_kind = None;
            existing.github_event_id = None;
        } else if existing.kind == GithubActionKind::Comment
            && existing.github_event_id.is_none()
            && let Some((event_kind, id)) = event
        {
            existing.github_event_kind = Some(event_kind);
            existing.github_event_id = Some(id);
        }
    } else {
        let (github_event_kind, github_event_id) =
            event.map_or((None, None), |(k, id)| (Some(k), Some(id)));
        result.actions.push(DetectedGithubAction {
            owner: item.0,
            repo: item.1,
            number: item.2,
            kind,
            github_event_kind,
            github_event_id,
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

fn select_repo(
    args: &[String],
    env_repo: Option<Repo>,
    default: Option<&Repo>,
) -> (Option<Repo>, bool) {
    for (i, arg) in args.iter().enumerate() {
        if matches!(arg.as_str(), "-R" | "--repo") {
            return (args.get(i + 1).and_then(|s| repo(s)), true);
        }
        if let Some(value) = arg
            .strip_prefix("--repo=")
            .or_else(|| arg.strip_prefix("-R").filter(|s| !s.is_empty()))
        {
            return (repo(value), true);
        }
    }
    if env_repo.is_some() {
        (env_repo, true)
    } else {
        (default.cloned(), false)
    }
}
type EndpointTarget = (
    GithubActionKind,
    Option<Target>,
    Option<Repo>,
    Option<GithubEventKind>,
    Option<GithubItemKind>,
);

fn endpoint(
    args: &[String],
    fallback: Option<&Repo>,
    fallback_explicit: bool,
) -> Option<EndpointTarget> {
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
            return Some((
                GithubActionKind::Create,
                None,
                resolved,
                None,
                Some(if parts[3] == "issues" {
                    GithubItemKind::Issue
                } else {
                    GithubItemKind::PullRequest
                }),
            ));
        }
        if parts.len() >= 6 && matches!(parts[5], "comments" | "reviews") {
            let target = resolved
                .as_ref()
                .and_then(|r| parts[4].parse().ok().map(|n| item(&r.0, &r.1, n)));
            let event = match (parts[3], parts[5]) {
                ("issues", "comments") => GithubEventKind::Comment,
                ("pulls", "comments") => GithubEventKind::ReviewComment,
                ("pulls", "reviews") => GithubEventKind::Review,
                _ => continue,
            };
            let explicit = !(placeholder(parts[1]) || placeholder(parts[2])) || fallback_explicit;
            let target = target.map(|item| {
                if explicit {
                    Target::Explicit(item)
                } else {
                    Target::InferredRepo(item)
                }
            });
            return Some((
                GithubActionKind::Comment,
                target,
                resolved,
                Some(event),
                None,
            ));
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
fn mcp_event_kind(name: &str) -> Option<GithubEventKind> {
    match name.rsplit("__").next()? {
        "add_issue_comment" | "create_issue_comment" => Some(GithubEventKind::Comment),
        "create_pull_request_review" | "create_and_submit_pull_request_review" => {
            Some(GithubEventKind::Review)
        }
        "add_pull_request_review_comment" | "add_comment_to_pending_review" => {
            Some(GithubEventKind::ReviewComment)
        }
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
    output_urls: Vec<Url>,
    output: Option<&'a Value>,
    texts: Vec<String>,
    default: Option<Repo>,
    result: ToolGithubActions,
    opaque: bool,
    failed: bool,
    phase: GithubActionKind,
    explicit_comment_targets: Vec<Item>,
}
impl Scan<'_> {
    fn record(
        &mut self,
        kind: GithubActionKind,
        target: Option<Target>,
        fallback_repo: Option<Repo>,
        default_event_kind: Option<GithubEventKind>,
        expected_item_kind: Option<GithubItemKind>,
    ) {
        if kind != self.phase {
            return;
        }
        if let Some(Target::Explicit(item)) = &target
            && kind == GithubActionKind::Comment
        {
            self.explicit_comment_targets.push(item.clone());
        }
        let authoritative = output_authoritative_urls(self.output, &self.texts);
        let standalone = output_standalone_urls(&self.texts);
        let valid = |url: &&Url| {
            if kind == GithubActionKind::Create {
                url.1.is_none()
                    && expected_item_kind.is_none_or(|expected| expected == url.2)
                    && !self.explicit_comment_targets.contains(&url.0)
            } else {
                true
            }
        };
        let auth: Vec<_> = authoritative.iter().filter(valid).collect();
        let standalone: Vec<_> = standalone.iter().filter(valid).collect();
        let fallback_event = default_event_kind.zip(output_id(self.output, &self.texts));
        let event_for = |target: &Item| {
            if kind != GithubActionKind::Comment {
                return None;
            }
            auth.iter()
                .chain(&standalone)
                .find_map(|url| (&url.0 == target).then_some(url.1).flatten())
                .or(fallback_event)
        };
        let confirmed = |target: &Item| {
            if kind == GithubActionKind::Create {
                auth.iter().chain(&standalone).any(|url| &url.0 == target)
            } else {
                auth.iter()
                    .chain(&standalone)
                    .any(|url| &url.0 == target && url.1.is_some())
                    || fallback_event.is_some() && auth.iter().any(|url| &url.0 == target)
            }
        };
        let mut targets = Vec::new();
        match target {
            Some(Target::Explicit(item)) => targets.push(item),
            Some(Target::InferredRepo(guessed)) => {
                let matching: Vec<_> = auth
                    .iter()
                    .chain(&standalone)
                    .filter(|url| url.0.2 == guessed.2)
                    .collect();
                let found = if kind == GithubActionKind::Comment {
                    matching
                        .iter()
                        .find(|url| url.1.is_some())
                        .copied()
                        .or_else(|| matching.first().copied())
                } else {
                    matching.first().copied()
                };
                targets.push(found.map_or(guessed, |url| url.0.clone()));
            }
            None if !auth.is_empty() => targets.extend(auth.iter().map(|url| url.0.clone())),
            None => {
                if let Some(item) =
                    (!self.failed)
                        .then_some(fallback_repo)
                        .flatten()
                        .and_then(|(owner, repo)| {
                            output_number(self.output, &self.texts).map(|n| (owner, repo, n))
                        })
                {
                    if kind != GithubActionKind::Create
                        || !self.explicit_comment_targets.contains(&item)
                    {
                        targets.push(item);
                    }
                } else {
                    targets.extend(standalone.iter().map(|url| url.0.clone()));
                }
            }
        }
        for target in targets {
            if (!self.failed || confirmed(&target))
                && !(kind == GithubActionKind::Create
                    && !confirmed(&target)
                    && self.result.actions.iter().any(|a| {
                        a.owner == target.0
                            && a.repo == target.1
                            && a.number == target.2
                            && a.kind == GithubActionKind::Comment
                    }))
            {
                let event = event_for(&target);
                add(&mut self.result, target, kind, event);
            }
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
            let (selected, selected_explicit) = select_repo(args, env, self.default.as_ref());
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
                let mut target = None;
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
                                | "--assignee"
                                | "-a"
                                | "--label"
                                | "-l"
                                | "--milestone"
                                | "-m"
                                | "--reviewer"
                                | "-r"
                                | "--base"
                                | "-B"
                                | "--head"
                                | "-H"
                                | "--template"
                                | "-T"
                        );
                        j += if takes_value { 2 } else { 1 };
                        continue;
                    }
                    target = urls(arg)
                        .into_iter()
                        .next()
                        .map(|u| Target::Explicit(u.0))
                        .or_else(|| {
                            let (owner, repo) = selected.as_ref()?;
                            let item = item(owner, repo, arg.parse().ok()?);
                            Some(if selected_explicit {
                                Target::Explicit(item)
                            } else {
                                Target::InferredRepo(item)
                            })
                        });
                    if target.is_some() {
                        break;
                    }
                    j += 1;
                }
                self.record(
                    kind,
                    if kind == GithubActionKind::Create {
                        None
                    } else {
                        target
                    },
                    selected,
                    match second {
                        "comment" => Some(GithubEventKind::Comment),
                        "review" => Some(GithubEventKind::Review),
                        _ => None,
                    },
                    if kind == GithubActionKind::Create {
                        Some(if first == "pr" {
                            GithubItemKind::PullRequest
                        } else {
                            GithubItemKind::Issue
                        })
                    } else {
                        None
                    },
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
                        let event = if joined.contains("addPullRequestReviewThreadReply") {
                            Some(GithubEventKind::ReviewComment)
                        } else if joined.contains("addPullRequestReview") {
                            Some(GithubEventKind::Review)
                        } else if joined.contains("addComment") {
                            Some(GithubEventKind::Comment)
                        } else {
                            None
                        };
                        self.record(
                            kind,
                            None,
                            selected,
                            event,
                            if joined.contains("createPullRequest") {
                                Some(GithubItemKind::PullRequest)
                            } else if joined.contains("createIssue") {
                                Some(GithubItemKind::Issue)
                            } else {
                                None
                            },
                        );
                    } else {
                        self.opaque = true;
                    }
                } else if let Some((kind, target, endpoint_repo, event, expected)) =
                    endpoint(args, selected.as_ref(), selected_explicit)
                {
                    self.record(kind, target, endpoint_repo, event, expected);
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
            if let Some((kind, target, endpoint_repo, event, expected)) =
                endpoint(args, self.default.as_ref(), false)
            {
                self.record(kind, target, endpoint_repo, event, expected);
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
    if !matches!(
        call.status,
        ToolCallStatus::Completed | ToolCallStatus::Failed
    ) {
        return ToolGithubActions::default();
    }
    let mut texts = crate::transcript::tool_content_details(
        &call.content,
        terminal_outputs,
        call.raw_output.as_ref(),
        crate::transcript::tool_status(&call.status),
    );
    if let Some(output) = &call.raw_output {
        if let Some(text) = output.as_str() {
            texts.push(text.to_owned());
        } else {
            texts.push(output.to_string());
        }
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
        failed: matches!(call.status, ToolCallStatus::Failed)
            || terminal_outputs
                .iter()
                .any(|r| r.exit_code.is_some_and(|code| code != 0)),
        phase: GithubActionKind::Comment,
        explicit_comment_targets: Vec::new(),
    };
    let tool_name = call.name.as_deref().unwrap_or(&call.title);
    for phase in [GithubActionKind::Comment, GithubActionKind::Create] {
        scan.phase = phase;
        if let Some(kind) = mcp_kind(tool_name).or_else(|| mcp_kind(&call.title)) {
            let name = if mcp_kind(tool_name).is_some() {
                tool_name
            } else {
                &call.title
            };
            let expected = match name.rsplit("__").next() {
                Some("create_issue") => Some(GithubItemKind::Issue),
                Some("create_pull_request") => Some(GithubItemKind::PullRequest),
                _ => None,
            };
            scan.record(
                kind,
                if kind == GithubActionKind::Comment {
                    input_target(call.raw_input.as_ref()).map(Target::Explicit)
                } else {
                    None
                },
                input_repo(call.raw_input.as_ref()).or_else(|| scan.default.clone()),
                mcp_event_kind(tool_name).or_else(|| mcp_event_kind(&call.title)),
                expected,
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
    }
    if scan.opaque {
        for ((owner, repo, number), _, _) in scan.output_urls {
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
        let terminal = call
            .raw_output
            .as_ref()
            .and_then(|v| v.get("output"))
            .and_then(Value::as_str)
            .map(|output| TerminalOutputRecord {
                terminal_id: "test".into(),
                output: output.to_owned().into(),
                truncated: false,
                exit_code: Some(0),
                signal: None,
            });
        extract_github_tool_actions(
            &call,
            &terminal.into_iter().collect::<Vec<_>>(),
            Some(("Default", "Repo")),
        )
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
            github_event_kind: id.map(|_| GithubEventKind::Comment),
            github_event_id: id,
        }
    }
    fn typed_action(
        owner: &str,
        repo: &str,
        number: u64,
        id: i64,
        event_kind: GithubEventKind,
    ) -> DetectedGithubAction {
        let mut result = action(GithubActionKind::Comment, owner, repo, number, Some(id));
        result.github_event_kind = Some(event_kind);
        result
    }
    // Hard-won: response body links must not become write targets.
    #[test]
    fn write_targets_ignore_body_links_and_keep_typed_ids() {
        let got = run(
            "gh api -X POST repos/acme/repo/issues/1/comments",
            json!({
                "html_url": "https://github.com/acme/repo/issues/1#issuecomment-55",
                "body": "see https://github.com/acme/repo/issues/2"
            }),
        );
        assert_eq!(
            got.actions,
            vec![typed_action(
                "acme",
                "repo",
                1,
                55,
                GithubEventKind::Comment
            )]
        );

        let call = ToolCall::new("test", "mcp")
            .name("add_issue_comment".to_owned())
            .status(ToolCallStatus::Completed)
            .raw_input(json!({"owner":"acme", "repo":"repo", "issue_number":1}))
            .raw_output(json!({"body":"see https://github.com/acme/repo/issues/2"}));
        assert_eq!(
            extract_github_tool_actions(&call, &[], None).actions,
            vec![action(GithubActionKind::Comment, "acme", "repo", 1, None)]
        );

        let got = run(
            "gh api -X POST repos/acme/repo/issues",
            json!({
                "html_url":"https://github.com/acme/repo/issues/10",
                "body":"depends on https://github.com/acme/repo/issues/2"
            }),
        );
        assert_eq!(
            got.actions,
            vec![action(GithubActionKind::Create, "acme", "repo", 10, None)]
        );

        let got = run(
            "gh pr comment --body 'fixes https://github.com/acme/repo/issues/2'",
            json!({"output":"https://github.com/acme/repo/pull/7#issuecomment-88"}),
        );
        assert_eq!(
            got.actions,
            vec![typed_action(
                "acme",
                "repo",
                7,
                88,
                GithubEventKind::Comment
            )]
        );

        for (endpoint, kind) in [
            ("comments", GithubEventKind::ReviewComment),
            ("reviews", GithubEventKind::Review),
        ] {
            let got = run(
                &format!("gh api -X POST repos/acme/repo/pulls/7/{endpoint}"),
                json!({"id":99}),
            );
            assert_eq!(got.actions, vec![typed_action("acme", "repo", 7, 99, kind)]);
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
            let path = if command.contains("issue create") || command.ends_with("/issues") {
                "issues"
            } else {
                "pull"
            };
            let got = run(
                command,
                json!({"output":format!("https://github.com/O/R/{path}/12")}),
            );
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
                vec![typed_action(
                    "o",
                    "r",
                    12,
                    99,
                    if command.contains("review") {
                        GithubEventKind::Review
                    } else {
                        GithubEventKind::Comment
                    }
                )],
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
            vec![typed_action(
                "default",
                "repo",
                7,
                18,
                GithubEventKind::ReviewComment
            )]
        );
        assert_eq!(run("gh api graphql -f query='mutation { createIssue(input: {}) { issue { number } } }'", json!({"url":"https://github.com/o/r/issues/3"})).actions, vec![action(GithubActionKind::Create, "o", "r", 3, None)]);
        assert_eq!(
            run(
                "gh api graphql -f query='mutation { addPullRequestReview(input: {}) { id } }'",
                json!({"url":"https://github.com/o/r/pull/8#pullrequestreview-33"})
            )
            .actions,
            vec![typed_action("o", "r", 8, 33, GithubEventKind::Review)]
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
                vec![if kind == GithubActionKind::Comment {
                    typed_action("o", "r", 12, 55, mcp_event_kind(name).unwrap())
                } else {
                    action(kind, "o", "r", 12, None)
                }],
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
            vec![action(GithubActionKind::Comment, "o", "r", 8, Some(22))]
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

    // Hard-won: compound commands can fail after a confirmed GitHub write.
    #[test]
    fn compound_receipts_and_inferred_repositories() {
        let result = run(
            "gh pr comment 8 -R o/r && gh pr create -R o/r",
            json!({"output":"https://github.com/o/r/pull/8#issuecomment-22\nhttps://github.com/o/r/pull/9"}),
        );
        assert_eq!(
            result.actions,
            vec![
                action(GithubActionKind::Comment, "o", "r", 8, Some(22)),
                action(GithubActionKind::Create, "o", "r", 9, None),
            ]
        );
        assert_eq!(
            run(
                "cd /other && gh issue comment 42 -b hi",
                json!({"output":"https://github.com/other/repo/issues/42#issuecomment-77"})
            )
            .actions,
            vec![action(
                GithubActionKind::Comment,
                "other",
                "repo",
                42,
                Some(77)
            )]
        );
        for (command, output, expected) in [
            (
                "gh pr comment 8 -R o/r -b hi && false",
                "https://github.com/o/r/pull/8#issuecomment-22",
                action(GithubActionKind::Comment, "o", "r", 8, Some(22)),
            ),
            (
                "gh pr create -R o/r && cargo test",
                "https://github.com/o/r/pull/42\ntest failed",
                action(GithubActionKind::Create, "o", "r", 42, None),
            ),
        ] {
            let call = ToolCall::new("test", "shell")
                .status(ToolCallStatus::Failed)
                .raw_input(json!({"command":command}));
            let terminal = TerminalOutputRecord {
                terminal_id: "test".into(),
                output: output.into(),
                truncated: false,
                exit_code: Some(1),
                signal: None,
            };
            assert_eq!(
                extract_github_tool_actions(&call, &[terminal], None).actions,
                vec![expected]
            );
        }
        for output in ["", "HTTP 403"] {
            let call = ToolCall::new("test", "shell")
                .status(ToolCallStatus::Failed)
                .raw_input(json!({"command":"gh pr comment 8 -R o/r"}))
                .raw_output(json!({"output":output}));
            assert_eq!(
                extract_github_tool_actions(&call, &[], None).actions,
                vec![]
            );
        }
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
        for status in [ToolCallStatus::Pending, ToolCallStatus::InProgress] {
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
