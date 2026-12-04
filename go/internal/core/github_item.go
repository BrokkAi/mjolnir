// Port of mj-core/src/github_item.rs.

package core

import (
	"encoding/json"
	"fmt"
	"strings"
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

// asciiLowercase is Rust's `str::to_ascii_lowercase`: only ASCII letters
// change.
func asciiLowercase(text string) string {
	return strings.Map(func(c rune) rune {
		if c >= 'A' && c <= 'Z' {
			return c + ('a' - 'A')
		}
		return c
	}, text)
}
