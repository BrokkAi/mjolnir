//! GitHub references shared by transcript readers.
use std::sync::LazyLock;

#[derive(Debug, Clone, PartialEq, Eq)]
pub struct GithubReference {
    pub owner: Option<String>,
    pub repo: Option<String>,
    pub number: u64,
    pub text: String,
    /// Byte offset of `text` in the parsed string.
    pub start: usize,
}

pub fn github_references(text: &str) -> Vec<GithubReference> {
    static REFERENCES: LazyLock<regex::Regex> = LazyLock::new(|| {
        regex::Regex::new(r"(?i)https://(?:github\.com/|api\.github\.com/repos/)([a-z0-9_-]+)/([a-z0-9_.-]+)/(?:issues|pulls?)/([0-9]+)|(?:([a-z0-9_-]+)/([a-z0-9_.-]+))?#([0-9]+)").unwrap()
    });
    REFERENCES
        .captures_iter(text)
        .filter_map(|capture| {
            let span = capture.get(0)?;
            let boundary = |c: char| c.is_alphanumeric() || matches!(c, '_' | '/' | '#' | '-');
            if text[..span.start()]
                .chars()
                .next_back()
                .is_some_and(boundary)
                || text[span.end()..]
                    .chars()
                    .next()
                    .is_some_and(|c| c.is_alphanumeric() || c == '_')
            {
                return None;
            }
            let (owner, repo, number) = if capture.get(3).is_some() {
                (1, 2, 3)
            } else {
                (4, 5, 6)
            };
            Some(GithubReference {
                owner: capture.get(owner).map(|m| m.as_str().to_owned()),
                repo: capture.get(repo).map(|m| m.as_str().to_owned()),
                number: capture.get(number)?.as_str().parse().ok()?,
                text: span.as_str().to_owned(),
                start: span.start(),
            })
        })
        .collect()
}

#[derive(Debug, Clone, PartialEq, Eq)]
pub enum GithubUrlAnchor {
    IssueComment(i64),
    PullRequestReview(i64),
    ReviewComment(i64),
}

pub fn github_url_anchors(text: &str) -> Vec<(GithubReference, Option<GithubUrlAnchor>)> {
    static ANCHOR: LazyLock<regex::Regex> = LazyLock::new(|| {
        regex::Regex::new(r"(?i)^#(issuecomment-|pullrequestreview-|discussion_r)([0-9]+)(?:\b|$)")
            .unwrap()
    });
    github_references(text)
        .into_iter()
        .filter_map(|reference| {
            if !reference.text.to_ascii_lowercase().starts_with("https://") {
                return None;
            }
            let suffix = &text[reference.start + reference.text.len()..];
            let anchor = ANCHOR.captures(suffix).and_then(|capture| {
                let id = capture[2].parse().ok()?;
                match capture[1].to_ascii_lowercase().as_str() {
                    "issuecomment-" => Some(GithubUrlAnchor::IssueComment(id)),
                    "pullrequestreview-" => Some(GithubUrlAnchor::PullRequestReview(id)),
                    "discussion_r" => Some(GithubUrlAnchor::ReviewComment(id)),
                    _ => None,
                }
            });
            Some((reference, anchor))
        })
        .collect()
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn url_anchors_handle_case_api_and_boundaries() {
        let urls = github_url_anchors(
            "HTTPS://GITHUB.COM/Org/Repo/pull/42#discussion_r91 https://api.github.com/repos/o/r/issues/17#issuecomment-23 https://github.com/o/r/pull/3#pullrequestreview-44 xhttps://github.com/o/r/issues/8 https://github.com/o/r/issues/9x",
        );
        assert_eq!(urls.len(), 3);
        assert_eq!(urls[0].1, Some(GithubUrlAnchor::ReviewComment(91)));
        assert_eq!(urls[1].1, Some(GithubUrlAnchor::IssueComment(23)));
        assert_eq!(urls[2].1, Some(GithubUrlAnchor::PullRequestReview(44)));
        assert_eq!(urls[1].0.number, 17);
        assert_eq!(
            github_references("https://api.github.com/repos/o/r/pulls/4")[0].number,
            4
        );
    }

    #[test]
    fn reference_boundaries_keep_numbers_and_repositories_distinct() {
        let references = github_references(
            "#12 #123 x#12 owner/repo#12 https://github.com/OWNER/repo/pull/12/files). #12x",
        );
        assert_eq!(
            references.iter().map(|r| r.number).collect::<Vec<_>>(),
            vec![12, 123, 12, 12]
        );
        assert_eq!(references[2].owner.as_deref(), Some("owner"));
        assert_eq!(references[3].repo.as_deref(), Some("repo"));
    }
}
