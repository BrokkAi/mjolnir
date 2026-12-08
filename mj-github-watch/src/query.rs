//! GitHub search queries matched locally against issue and pull request state.
//!
//! The parser accepts the subset of GitHub's issue search syntax that can be
//! decided from one item's own state (kind, open or closed, author, labels,
//! assignees, title and body). Everything else is refused by name so that no
//! term is ever dropped silently. Nothing here touches the network or the
//! database.

use anyhow::{Result, bail, ensure};
use mj_core::github_item::GithubItemKind;

const SUPPORTED_TERMS: &str = "repo:owner/name, is:issue, is:pr, is:open, is:closed, type:issue, \
type:pr, state:open, state:closed, author:, assignee:, label:, no:label, no:assignee, \
in:title, in:body, sort: (ignored), and plain words or \"quoted phrases\" \
(-author:, -assignee: and -label: may be negated)";

/// One item's state as seen by a query.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct GithubItemState {
    pub kind: GithubItemKind,
    pub open: bool,
    pub author: String,
    pub labels: Vec<String>,
    pub assignees: Vec<String>,
    pub title: String,
    pub body: String,
}

/// A parsed query. The stored form is [`GithubQuery::normalized`], which parses
/// back to an equal query.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct GithubQuery {
    owner: String,
    repo: String,
    kind: Option<GithubItemKind>,
    open: Option<bool>,
    author: Option<String>,
    not_authors: Vec<String>,
    /// Every entry must be satisfied; an entry is satisfied by any of its labels.
    labels: Vec<Vec<String>>,
    not_labels: Vec<String>,
    no_label: bool,
    assignee: Option<String>,
    not_assignees: Vec<String>,
    no_assignee: bool,
    in_title: bool,
    in_body: bool,
    /// Each term is the words of one bare word or quoted phrase, as written.
    text: Vec<Vec<String>>,
    sort_ignored: Vec<String>,
}

#[derive(Default)]
struct Builder {
    repo: Option<(String, String)>,
    kind: Option<GithubItemKind>,
    open: Option<bool>,
    author: Option<String>,
    not_authors: Vec<String>,
    labels: Vec<Vec<String>>,
    not_labels: Vec<String>,
    no_label: bool,
    assignee: Option<String>,
    not_assignees: Vec<String>,
    no_assignee: bool,
    in_title: bool,
    in_body: bool,
    in_seen: bool,
    text: Vec<Vec<String>>,
    sort_ignored: Vec<String>,
}

/// Parse search text or a GitHub search URL. `default_repo` names the
/// repository to use when the query has no `repo:` term and the URL has none.
pub fn parse_github_query(input: &str, default_repo: Option<(&str, &str)>) -> Result<GithubQuery> {
    let input = input.trim();
    ensure!(!input.is_empty(), "the GitHub query is empty");
    let mut builder = Builder::default();
    let mut implied_kind = None;
    let mut url_repo = None;
    let text = if input.starts_with("http://") || input.starts_with("https://") {
        let (text, repo, kind) = read_search_url(input)?;
        url_repo = repo;
        implied_kind = kind;
        text
    } else {
        input.to_owned()
    };
    for token in tokenize(&text)? {
        builder.term(&token)?;
    }
    if let Some((owner, repo)) = url_repo {
        match &builder.repo {
            Some((o, r)) if !(o.eq_ignore_ascii_case(&owner) && r.eq_ignore_ascii_case(&repo)) => {
                bail!(
                    "the URL searches {owner}/{repo} but the query says repo:{o}/{r}; use one repository"
                )
            }
            _ => builder.repo = Some((owner, repo)),
        }
    }
    if builder.kind.is_none() {
        builder.kind = implied_kind;
    }
    if builder.repo.is_none() {
        let Some((owner, repo)) = default_repo else {
            bail!("add repo:owner/name; this session does not have exactly one GitHub repository");
        };
        builder.repo = Some((owner.to_owned(), repo.to_owned()));
    }
    builder.finish()
}

/// The search text, the repository the URL path names, and the kind it implies.
type SearchUrl = (String, Option<(String, String)>, Option<GithubItemKind>);

fn read_search_url(input: &str) -> Result<SearchUrl> {
    let url = url::Url::parse(input).map_err(|error| anyhow::anyhow!("invalid URL: {error}"))?;
    ensure!(
        matches!(url.host_str(), Some("github.com" | "www.github.com")),
        "only github.com search URLs are supported"
    );
    let segments: Vec<&str> = url
        .path_segments()
        .map(|segments| segments.filter(|s| !s.is_empty()).collect())
        .unwrap_or_default();
    let (repo, section) = match segments.as_slice() {
        [section] => (None, *section),
        [owner, repo, section] => (Some((owner.to_string(), repo.to_string())), *section),
        _ => bail!(
            "expected a GitHub search URL such as https://github.com/owner/repo/issues?q=... or https://github.com/issues?q=..."
        ),
    };
    let implied = match section {
        "issues" => GithubItemKind::Issue,
        "pulls" => GithubItemKind::PullRequest,
        _ => bail!("expected a GitHub search URL ending in /issues or /pulls, not /{section}"),
    };
    let Some((_, q)) = url.query_pairs().find(|(name, _)| name == "q") else {
        bail!("the GitHub search URL has no q parameter");
    };
    Ok((q.into_owned(), repo, Some(implied)))
}

/// Split on whitespace outside double quotes. Tokens keep their quotes.
fn tokenize(text: &str) -> Result<Vec<String>> {
    let mut tokens = Vec::new();
    let mut current = String::new();
    let mut quoted = false;
    for ch in text.chars() {
        match ch {
            '"' => {
                quoted = !quoted;
                current.push(ch);
            }
            c if c.is_whitespace() && !quoted => {
                if !current.is_empty() {
                    tokens.push(std::mem::take(&mut current));
                }
            }
            c => current.push(c),
        }
    }
    ensure!(!quoted, "the GitHub query has an unterminated double quote");
    if !current.is_empty() {
        tokens.push(current);
    }
    Ok(tokens)
}

fn unsupported(term: &str) -> anyhow::Error {
    anyhow::anyhow!("unsupported search term `{term}`; supported terms: {SUPPORTED_TERMS}")
}

fn unquote(value: &str) -> Option<&str> {
    let inner = value.strip_prefix('"')?.strip_suffix('"')?;
    (!inner.contains('"')).then_some(inner)
}

/// Split a qualifier value on commas outside quotes and remove the quotes.
fn value_list(term: &str, value: &str) -> Result<Vec<String>> {
    let mut items = Vec::new();
    let mut current = String::new();
    let mut quoted = false;
    for ch in value.chars() {
        match ch {
            '"' => quoted = !quoted,
            ',' if !quoted => items.push(std::mem::take(&mut current)),
            c => current.push(c),
        }
    }
    items.push(current);
    ensure!(
        items.iter().all(|item| !item.trim().is_empty()),
        "the term `{term}` has an empty value"
    );
    Ok(items
        .into_iter()
        .map(|item| item.trim().to_owned())
        .collect())
}

fn login(term: &str, value: &str) -> Result<String> {
    let [login] = value_list(term, value)?
        .try_into()
        .map_err(|_| anyhow::anyhow!("the term `{term}` takes one login, not a list"))?;
    ensure!(
        !login.starts_with('@'),
        "unsupported search term `{term}`; @me and @-prefixed names are not supported, use the login"
    );
    ensure!(
        valid_login(&login),
        "the term `{term}` needs a GitHub login: letters, digits and hyphens, optionally ending in [bot], or app/<name>"
    );
    Ok(login)
}

/// GitHub login syntax: letters, digits and hyphens, optionally ending in
/// `[bot]`, or `app/<slug>`.
fn valid_login(login: &str) -> bool {
    let name = |text: &str| {
        text.starts_with(|c: char| c.is_ascii_alphanumeric())
            && text.chars().all(|c| c.is_ascii_alphanumeric() || c == '-')
    };
    match login.strip_prefix("app/") {
        Some(slug) => name(slug),
        None => name(login.strip_suffix("[bot]").unwrap_or(login)),
    }
}

/// Repository owners and names use these characters only.
fn valid_repository_part(text: &str) -> bool {
    !text.is_empty()
        && text
            .chars()
            .all(|c| c.is_ascii_alphanumeric() || matches!(c, '-' | '_' | '.'))
}

/// The words of `text`, split on anything that is not a letter or digit, in the
/// spelling given. Case is folded only when words are compared: lowercasing
/// first can create characters, such as the combining mark in `İ`, that split
/// the word when the text is tokenized again.
fn words(text: &str) -> Vec<String> {
    text.split(|c: char| !c.is_alphanumeric())
        .filter(|word| !word.is_empty())
        .map(str::to_owned)
        .collect()
}

fn folded(words: &[String]) -> Vec<String> {
    words.iter().map(|word| word.to_lowercase()).collect()
}

fn contains_run(haystack: &[String], needle: &[String]) -> bool {
    !needle.is_empty()
        && haystack
            .windows(needle.len())
            .any(|window| window == needle)
}

impl Builder {
    fn term(&mut self, token: &str) -> Result<()> {
        let (negated, rest) = match token.strip_prefix('-') {
            Some(rest) if !rest.is_empty() => (true, rest),
            _ => (false, token),
        };
        // `review-requested:alice` is a qualifier GitHub knows and we refuse,
        // not three words of text.
        let qualifier_end = rest.find(':').filter(|&end| {
            end > 0
                && rest[..end]
                    .chars()
                    .all(|c| c.is_ascii_alphanumeric() || matches!(c, '-' | '_'))
        });
        let Some(end) = qualifier_end else {
            return self.free_text(token, negated, rest);
        };
        let name = rest[..end].to_ascii_lowercase();
        let value = &rest[end + 1..];
        ensure!(!value.is_empty(), "the term `{token}` has an empty value");
        if negated && !matches!(name.as_str(), "author" | "assignee" | "label") {
            return Err(unsupported(token));
        }
        match name.as_str() {
            "repo" => {
                let value = unquote(value).unwrap_or(value);
                let Some((owner, repo)) = value.split_once('/') else {
                    bail!("the term `{token}` must name a repository as repo:owner/name");
                };
                ensure!(
                    valid_repository_part(owner) && valid_repository_part(repo),
                    "the term `{token}` must name a repository as repo:owner/name"
                );
                let new = (owner.to_owned(), repo.to_owned());
                if let Some(old) = &self.repo {
                    ensure!(
                        old.0.eq_ignore_ascii_case(&new.0) && old.1.eq_ignore_ascii_case(&new.1),
                        "only one repo: term is supported; this query names {}/{} and {}/{}",
                        old.0,
                        old.1,
                        new.0,
                        new.1
                    );
                }
                self.repo = Some(new);
            }
            "is" | "type" | "state" => self.kind_or_state(token, &name, value)?,
            "author" => {
                let login = login(token, value)?;
                if negated {
                    self.not_authors.push(login);
                } else {
                    ensure!(
                        self.author
                            .as_ref()
                            .is_none_or(|a| a.eq_ignore_ascii_case(&login)),
                        "only one author: term is supported; use -author: to exclude others"
                    );
                    self.author = Some(login);
                }
            }
            "assignee" => {
                let login = login(token, value)?;
                if negated {
                    self.not_assignees.push(login);
                } else {
                    ensure!(
                        self.assignee
                            .as_ref()
                            .is_none_or(|a| a.eq_ignore_ascii_case(&login)),
                        "only one assignee: term is supported; use -assignee: to exclude others"
                    );
                    self.assignee = Some(login);
                }
            }
            "label" => {
                let labels = value_list(token, value)?;
                if negated {
                    self.not_labels.extend(labels);
                } else {
                    self.labels.push(labels);
                }
            }
            "no" => match value.to_ascii_lowercase().as_str() {
                "label" => self.no_label = true,
                "assignee" => self.no_assignee = true,
                _ => return Err(unsupported(token)),
            },
            "sort" => self.sort_ignored.push(value.to_owned()),
            "in" => {
                self.in_seen = true;
                for place in value_list(token, value)? {
                    match place.to_ascii_lowercase().as_str() {
                        "title" => self.in_title = true,
                        "body" => self.in_body = true,
                        "comments" => bail!(
                            "matching text in comments is not supported yet (BrokkAi/mjolnir#1836)"
                        ),
                        _ => return Err(unsupported(token)),
                    }
                }
            }
            _ => return Err(unsupported(token)),
        }
        Ok(())
    }

    fn kind_or_state(&mut self, token: &str, name: &str, value: &str) -> Result<()> {
        let value = value.to_ascii_lowercase();
        let kind = match (name, value.as_str()) {
            ("is" | "type", "issue") => Some(GithubItemKind::Issue),
            ("is" | "type", "pr") => Some(GithubItemKind::PullRequest),
            _ => None,
        };
        if let Some(kind) = kind {
            ensure!(
                self.kind.is_none_or(|existing| existing == kind),
                "the query asks for both issues and pull requests; `{token}` conflicts with the earlier kind"
            );
            self.kind = Some(kind);
            return Ok(());
        }
        let open = match (name, value.as_str()) {
            ("is" | "state", "open") => true,
            ("is" | "state", "closed") => false,
            _ => return Err(unsupported(token)),
        };
        ensure!(
            self.open.is_none_or(|existing| existing == open),
            "the query asks for both open and closed items; `{token}` conflicts with the earlier state"
        );
        self.open = Some(open);
        Ok(())
    }

    fn free_text(&mut self, token: &str, negated: bool, rest: &str) -> Result<()> {
        if negated {
            return Err(unsupported(token));
        }
        let phrase = if let Some(inner) = unquote(rest) {
            inner
        } else if rest.contains('"') {
            return Err(unsupported(token));
        } else {
            if matches!(rest, "OR" | "AND" | "NOT") || rest.contains('(') || rest.contains(')') {
                return Err(unsupported(token));
            }
            rest
        };
        let words = words(phrase);
        ensure!(
            !words.is_empty(),
            "the search text `{token}` has no letters or digits to match"
        );
        self.text.push(words);
        Ok(())
    }

    fn finish(self) -> Result<GithubQuery> {
        let (owner, repo) = self
            .repo
            .expect("the repository is resolved before finishing");
        let (in_title, in_body) = if self.in_seen {
            (self.in_title, self.in_body)
        } else {
            (true, true)
        };
        Ok(GithubQuery {
            owner: owner.to_ascii_lowercase(),
            repo: repo.to_ascii_lowercase(),
            kind: self.kind,
            open: self.open,
            author: self.author,
            not_authors: self.not_authors,
            labels: self.labels,
            not_labels: self.not_labels,
            no_label: self.no_label,
            assignee: self.assignee,
            not_assignees: self.not_assignees,
            no_assignee: self.no_assignee,
            in_title,
            in_body,
            text: self.text,
            sort_ignored: self.sort_ignored,
        })
    }
}

/// Whether the feed's `login` is the author a query names. GitHub's search
/// names an app `app/<slug>`, while the feed reports its bot login `<slug>[bot]`.
fn is_author(wanted: &str, login: &str) -> bool {
    match wanted
        .get(..4)
        .filter(|prefix| prefix.eq_ignore_ascii_case("app/"))
    {
        Some(_) => login
            .strip_suffix("[bot]")
            .is_some_and(|slug| slug.eq_ignore_ascii_case(&wanted[4..])),
        None => wanted.eq_ignore_ascii_case(login),
    }
}

fn has(list: &[String], name: &str) -> bool {
    list.iter().any(|item| item.eq_ignore_ascii_case(name))
}

/// A label as `normalized()` writes it: quoted whenever bare text would be
/// read differently, such as a space, comma or colon, a leading `-`, or a
/// reserved operator word. Parsing never produces a label with a quote in it.
fn quote_if_needed(value: &str) -> String {
    if value
        .chars()
        .any(|c| c.is_whitespace() || matches!(c, ',' | ':' | '(' | ')'))
        || value.starts_with('-')
        || matches!(value, "OR" | "AND" | "NOT")
    {
        format!("\"{value}\"")
    } else {
        value.to_owned()
    }
}

impl GithubQuery {
    /// The repository owner, lowercase as the watcher stores it.
    pub fn owner(&self) -> &str {
        &self.owner
    }

    /// The repository name, lowercase as the watcher stores it.
    pub fn repo(&self) -> &str {
        &self.repo
    }

    pub fn matches(&self, item: &GithubItemState) -> bool {
        if self.kind.is_some_and(|kind| kind != item.kind)
            || self.open.is_some_and(|open| open != item.open)
        {
            return false;
        }
        if self
            .author
            .as_ref()
            .is_some_and(|author| !is_author(author, &item.author))
            || self
                .not_authors
                .iter()
                .any(|author| is_author(author, &item.author))
        {
            return false;
        }
        if !self
            .labels
            .iter()
            .all(|any| any.iter().any(|label| has(&item.labels, label)))
            || self.not_labels.iter().any(|label| has(&item.labels, label))
            || (self.no_label && !item.labels.is_empty())
        {
            return false;
        }
        if self
            .assignee
            .as_ref()
            .is_some_and(|assignee| !has(&item.assignees, assignee))
            || self.not_assignees.iter().any(|a| has(&item.assignees, a))
            || (self.no_assignee && !item.assignees.is_empty())
        {
            return false;
        }
        if self.text.is_empty() {
            return true;
        }
        let title = if self.in_title {
            folded(&words(&item.title))
        } else {
            Vec::new()
        };
        let body = if self.in_body {
            folded(&words(&item.body))
        } else {
            Vec::new()
        };
        self.text
            .iter()
            .map(|term| folded(term))
            .all(|term| contains_run(&title, &term) || contains_run(&body, &term))
    }

    /// A canonical query text that parses back to an equal query.
    pub fn normalized(&self) -> String {
        let mut terms = vec![format!("repo:{}/{}", self.owner, self.repo)];
        match self.kind {
            Some(GithubItemKind::Issue) => terms.push("is:issue".into()),
            Some(GithubItemKind::PullRequest) => terms.push("is:pr".into()),
            None => {}
        }
        match self.open {
            Some(true) => terms.push("is:open".into()),
            Some(false) => terms.push("is:closed".into()),
            None => {}
        }
        terms.extend(self.author.iter().map(|a| format!("author:{a}")));
        terms.extend(self.not_authors.iter().map(|a| format!("-author:{a}")));
        for any in &self.labels {
            let any: Vec<String> = any.iter().map(|l| quote_if_needed(l)).collect();
            terms.push(format!("label:{}", any.join(",")));
        }
        terms.extend(
            self.not_labels
                .iter()
                .map(|l| format!("-label:{}", quote_if_needed(l))),
        );
        if self.no_label {
            terms.push("no:label".into());
        }
        terms.extend(self.assignee.iter().map(|a| format!("assignee:{a}")));
        terms.extend(self.not_assignees.iter().map(|a| format!("-assignee:{a}")));
        if self.no_assignee {
            terms.push("no:assignee".into());
        }
        match (self.in_title, self.in_body) {
            (true, true) => {}
            (true, false) => terms.push("in:title".into()),
            (false, true) => terms.push("in:body".into()),
            (false, false) => terms.push("in:".into()),
        }
        for term in &self.text {
            // A lone operator word would read as an operator, so it is quoted.
            terms.push(
                if term.len() == 1 && !matches!(term[0].as_str(), "OR" | "AND" | "NOT") {
                    term[0].clone()
                } else {
                    format!("\"{}\"", term.join(" "))
                },
            );
        }
        terms.join(" ")
    }

    /// A plain-English sentence for what the query selects.
    pub fn interpretation(&self) -> String {
        let mut text = String::new();
        if let Some(open) = self.open {
            text.push_str(if open { "open " } else { "closed " });
        }
        text.push_str(match self.kind {
            Some(GithubItemKind::Issue) => "issues",
            Some(GithubItemKind::PullRequest) => "pull requests",
            None => "issues and pull requests",
        });
        text.push_str(&format!(" in {}/{}", self.owner, self.repo));
        if let Some(author) = &self.author {
            text.push_str(&format!(" by {author}"));
        }
        if !self.not_authors.is_empty() {
            text.push_str(&format!(" not by {}", self.not_authors.join(", ")));
        }
        if let Some(assignee) = &self.assignee {
            text.push_str(&format!(" assigned to {assignee}"));
        }
        if !self.not_assignees.is_empty() {
            text.push_str(&format!(
                " not assigned to {}",
                self.not_assignees.join(", ")
            ));
        }
        if self.no_assignee {
            text.push_str(" with no assignee");
        }
        let quoted = |label: &String| format!("\"{label}\"");
        for any in &self.labels {
            let any: Vec<String> = any.iter().map(quoted).collect();
            text.push_str(&format!(" with label {}", any.join(" or ")));
        }
        if !self.not_labels.is_empty() {
            let labels: Vec<String> = self.not_labels.iter().map(quoted).collect();
            text.push_str(&format!(" without label {}", labels.join(" or ")));
        }
        if self.no_label {
            text.push_str(" with no label");
        }
        if !self.text.is_empty() {
            let terms: Vec<String> = self
                .text
                .iter()
                .map(|term| format!("\"{}\"", term.join(" ")))
                .collect();
            let place = match (self.in_title, self.in_body) {
                (true, true) => "the title or body",
                (true, false) => "the title",
                (false, true) => "the body",
                (false, false) => "nothing",
            };
            text.push_str(&format!(", containing {} in {place}", terms.join(" and ")));
        }
        if !self.sort_ignored.is_empty() {
            let sorts: Vec<String> = self
                .sort_ignored
                .iter()
                .map(|s| format!("sort:{s}"))
                .collect();
            text.push_str(&format!(" ({} ignored)", sorts.join(", ")));
        }
        text
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use std::fmt::Write as _;

    fn state(
        kind: GithubItemKind,
        open: bool,
        author: &str,
        labels: &[&str],
        assignees: &[&str],
        title: &str,
        body: &str,
    ) -> GithubItemState {
        GithubItemState {
            kind,
            open,
            author: author.into(),
            labels: labels.iter().map(|s| s.to_string()).collect(),
            assignees: assignees.iter().map(|s| s.to_string()).collect(),
            title: title.into(),
            body: body.into(),
        }
    }

    #[test]
    fn golden_github_query_interpretations() {
        let default = Some(("BrokkAi", "mjolnir"));
        let inputs = [
            "repo:BrokkAi/mjolnir is:issue author:alice label:bug \"crash\" sort:updated-desc",
            "https://github.com/BrokkAi/mjolnir/issues?q=is%3Aissue+is%3Aopen+label%3Abug",
            // The repository's spelling is not part of a query's identity.
            "repo:brokkai/mjolnir is:issue",
            "https://github.com/BrokkAi/mjolnir/issues?q=is%3Aissue",
            "https://github.com/BrokkAi/mjolnir/pulls?q=review-requested%3Aalice",
            "https://github.com/BrokkAi/mjolnir/pulls?q=is%3Aopen+draft+%22flaky+test%22",
            "https://github.com/BrokkAi/mjolnir/issues?q=author%3Aalice",
            "https://github.com/BrokkAi/mjolnir/issues?q=is%3Apr+label%3Abug",
            "https://github.com/issues?q=repo%3ABrokkAi%2Fmjolnir+is%3Aclosed",
            "https://github.com/issues?q=is%3Aissue",
            "https://github.com/BrokkAi/mjolnir/issues?q=repo%3Aother%2Frepo",
            "https://github.com/BrokkAi/mjolnir/issues",
            "https://example.com/BrokkAi/mjolnir/issues?q=is%3Aissue",
            "https://github.com/BrokkAi/mjolnir/actions?q=x",
            "is:open label:\"good first issue\" no:assignee",
            "is:pr label:bug,\"help wanted\" label:docs -label:wontfix -author:dependabot",
            "is:closed assignee:bob -assignee:carol no:label",
            "\"naïve café\" in:title",
            "is:issue in:body in:title,body panic",
            "crash-report",
            "sort:created-asc sort:comments-desc is:open",
            "repo:acme/widgets is:issue",
            "repo:acme/widgets repo:acme/gadgets",
            "REPO:ACME/Widgets repo:acme/widgets IS:Issue",
            "",
            "   ",
            "is:issue is:pr",
            "is:open is:closed",
            "author:alice author:bob",
            "assignee:alice assignee:bob",
            "in:comments crash",
            "in:title,comments crash",
            "in:labels crash",
            "org:BrokkAi is:issue",
            "user:alice",
            "milestone:v1",
            "created:>2026-01-01",
            "is:merged",
            "mentions:alice",
            "-word",
            "-is:open",
            "crash OR panic",
            "crash AND panic",
            "NOT crash",
            "(crash panic)",
            "label:bug)",
            "no:milestone",
            "author:@me",
            "label:",
            "label:a,,b",
            "\"unterminated",
            "!!!",
            "repo:acme",
            "repo:acme/widgets/extra",
            "is:issue \"OR\" label:\"OR\"",
            "-author:\"alice bob\"",
            "author:alice bob",
            "author:dependabot[bot] -author:app/renovate assignee:octo-cat",
            "author:-alice",
            "assignee:a_b",
            "label:\"a,b\" label:\"x:y\" label:\"-neg\" -label:\"w z\"",
            "\"foo:bar\"",
            "İstanbul",
            "Crash-Report in:title",
            "\"-x\"",
            "\"(paren)\" label:\"(x)\"",
            "repo:\"a b/c\"",
        ];
        let mut output = String::new();
        for input in inputs {
            writeln!(output, "input: {input:?}").unwrap();
            match parse_github_query(input, default) {
                Ok(query) => {
                    let normalized = query.normalized();
                    // `sort:` is ignored, so the canonical form drops it.
                    let mut canonical = query.clone();
                    canonical.sort_ignored.clear();
                    let reparsed = parse_github_query(&normalized, None).unwrap();
                    assert_eq!(
                        reparsed, canonical,
                        "normalized form must parse back to the same query: {normalized}"
                    );
                    assert_eq!(reparsed.normalized(), normalized);
                    assert_eq!(reparsed.interpretation(), canonical.interpretation());
                    writeln!(output, "  normalized: {normalized}").unwrap();
                    writeln!(output, "  interpretation: {}", query.interpretation()).unwrap();
                }
                Err(error) => writeln!(output, "  error: {error}").unwrap(),
            }
        }
        writeln!(output, "input: \"is:issue\" without a default repository").unwrap();
        writeln!(
            output,
            "  error: {}",
            parse_github_query("is:issue", None).unwrap_err()
        )
        .unwrap();
        mj_core::golden::assert_golden(
            env!("CARGO_MANIFEST_DIR"),
            "github-query-interpretations",
            &output,
        );
    }

    #[test]
    fn golden_github_query_matches() {
        use GithubItemKind::{Issue, PullRequest};
        let items = [
            (
                "crash issue",
                state(
                    Issue,
                    true,
                    "Alice",
                    &["Bug", "good first issue"],
                    &["bob"],
                    "Crash when resizing",
                    "The window crashes. Stack: panic in layout",
                ),
            ),
            (
                "closed report",
                state(
                    Issue,
                    false,
                    "carol",
                    &["docs"],
                    &[],
                    "Docs typo",
                    "A crash report was filed.",
                ),
            ),
            (
                "bot item",
                state(Issue, true, "Dependabot[bot]", &[], &[], "Bump deps", ""),
            ),
            (
                "unicode case",
                state(Issue, true, "dave", &[], &[], "İstanbul trip", ""),
            ),
            (
                "split phrase",
                state(
                    PullRequest,
                    true,
                    "alice",
                    &[],
                    &["bob", "dave"],
                    "Report the crash",
                    "naïve café menu",
                ),
            ),
        ];
        let queries = [
            "is:issue",
            "is:pr",
            "is:open",
            "is:closed",
            "author:alice",
            "-author:alice",
            "label:bug",
            "label:BUG,docs",
            "label:bug label:docs",
            "label:\"good first issue\"",
            "-label:bug",
            "no:label",
            "assignee:bob",
            "assignee:dave",
            "-assignee:dave",
            "no:assignee",
            "crash",
            "crashes",
            "\"crash report\"",
            "\"report the\"",
            "crash in:title",
            "crash in:body",
            "\"naïve café\"",
            "NAÏVE",
            "İstanbul",
            "İSTANBUL",
            "author:app/dependabot",
            "-author:app/DEPENDABOT",
            "author:dependabot",
            "author:dependabot[bot]",
            "panic layout",
            "is:issue is:open label:bug crash",
            "stack",
        ];
        let mut output = String::new();
        for (name, _) in &items {
            write!(output, "{name}\t").unwrap();
        }
        output.push('\n');
        for text in queries {
            let query = parse_github_query(text, Some(("o", "r"))).unwrap();
            let marks: Vec<&str> = items
                .iter()
                .map(|(_, item)| if query.matches(item) { "match" } else { "-" })
                .collect();
            writeln!(output, "{text:?}: {}", marks.join(" | ")).unwrap();
        }
        mj_core::golden::assert_golden(env!("CARGO_MANIFEST_DIR"), "github-query-matches", &output);
    }
}
