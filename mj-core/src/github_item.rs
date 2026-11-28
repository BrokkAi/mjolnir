use serde::{Deserialize, Serialize};

#[derive(Debug, Clone, Copy, PartialEq, Eq, Serialize, Deserialize)]
#[serde(rename_all = "snake_case")]
pub enum GithubItemKind {
    Issue,
    PullRequest,
}

/// Separate GitHub ID spaces for comment and review activity so an ID from
/// one space never collides with another space or a lifecycle event.
#[derive(Debug, Clone, Copy, PartialEq, Eq, Hash)]
pub enum GithubEventKind {
    Comment,
    Review,
    ReviewComment,
}

impl GithubEventKind {
    pub fn as_str(self) -> &'static str {
        match self {
            Self::Comment => "comment",
            Self::Review => "review",
            Self::ReviewComment => "review_comment",
        }
    }

    pub fn parse(value: &str) -> Option<Self> {
        match value {
            "comment" => Some(Self::Comment),
            "review" => Some(Self::Review),
            "review_comment" => Some(Self::ReviewComment),
            _ => None,
        }
    }
}
