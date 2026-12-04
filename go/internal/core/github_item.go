// Port of mj-core/src/github_item.rs.

package core

import (
	"encoding/json"
	"fmt"
)

type GithubItemKind string

const (
	GithubItemKindIssue       GithubItemKind = "issue"
	GithubItemKindPullRequest GithubItemKind = "pull_request"
)

func (k *GithubItemKind) UnmarshalJSON(data []byte) error {
	var text string
	if err := json.Unmarshal(data, &text); err != nil {
		return err
	}
	switch GithubItemKind(text) {
	case GithubItemKindIssue, GithubItemKindPullRequest:
		*k = GithubItemKind(text)
		return nil
	}
	return fmt.Errorf("unknown variant `%s`, expected `issue` or `pull_request`", text)
}

// GithubEventKind separates GitHub ID spaces for comment and review activity
// so an ID from one space never collides with another space or a lifecycle
// event.
type GithubEventKind string

const (
	GithubEventKindComment       GithubEventKind = "comment"
	GithubEventKindReview        GithubEventKind = "review"
	GithubEventKindReviewComment GithubEventKind = "review_comment"
)

func (k GithubEventKind) AsStr() string { return string(k) }

func ParseGithubEventKind(value string) (GithubEventKind, bool) {
	switch kind := GithubEventKind(value); kind {
	case GithubEventKindComment, GithubEventKindReview, GithubEventKindReviewComment:
		return kind, true
	}
	return "", false
}

// ASCIILowercase is Rust's `str::to_ascii_lowercase`: only ASCII letters
// change, so a non-ASCII letter such as the Kelvin sign stays as it is.
func ASCIILowercase(text string) string {
	lowered := []byte(text)
	for i, c := range lowered {
		if 'A' <= c && c <= 'Z' {
			lowered[i] = c + 'a' - 'A'
		}
	}
	return string(lowered)
}
