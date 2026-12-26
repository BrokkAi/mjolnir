// Port of the tests in mj-core/src/github_reference.rs.

package core

import (
	"slices"
	"strings"
	"testing"
)

func TestReferenceBoundariesKeepNumbersAndRepositoriesDistinct(t *testing.T) {
	references := GithubReferences("#12 #123 x#12 owner/repo#12 https://github.com/OWNER/repo/pull/12/files). #12x")
	var numbers []uint64
	for _, reference := range references {
		numbers = append(numbers, reference.Number)
	}
	if !slices.Equal(numbers, []uint64{12, 123, 12, 12}) {
		t.Fatalf("numbers = %v", numbers)
	}
	if references[2].Owner == nil || *references[2].Owner != "owner" {
		t.Fatalf("owner = %v", references[2].Owner)
	}
	if references[3].Repo == nil || *references[3].Repo != "repo" {
		t.Fatalf("repo = %v", references[3].Repo)
	}
}

func TestURLAnchorsHandleCaseAPIAndBoundaries(t *testing.T) {
	urls := GithubURLAnchors("HTTPS://GITHUB.COM/Org/Repo/pull/42#discussion_r91 https://api.github.com/repos/o/r/issues/17#issuecomment-23 https://github.com/o/r/pull/3#pullrequestreview-44 xhttps://github.com/o/r/issues/8 https://github.com/o/r/issues/9x")
	if len(urls) != 3 {
		t.Fatalf("urls %+v", urls)
	}
	for index, want := range []GithubURLAnchor{
		GithubURLAnchorReviewComment{ID: 91},
		GithubURLAnchorIssueComment{ID: 23},
		GithubURLAnchorPullRequestReview{ID: 44},
	} {
		if urls[index].Anchor != want {
			t.Fatalf("anchor %d: %#v, want %#v", index, urls[index].Anchor, want)
		}
	}
	if urls[1].Reference.Number != 17 {
		t.Fatalf("number %d", urls[1].Reference.Number)
	}
	if got := GithubReferences("https://api.github.com/repos/o/r/pulls/4"); len(got) == 0 || got[0].Number != 4 {
		t.Fatalf("references %+v", got)
	}
}

func TestFormatGithubItemTitle(t *testing.T) {
	repo, blank := " BrokkAi/Repo ", " "
	for _, tc := range []struct {
		repo   *string
		number uint64
		title  string
		limit  int
		want   string
	}{
		{nil, 42, "Fix crash", 0, "#42 (Fix crash)"},
		{&repo, 37, "Track setup", 80, "BrokkAi/Repo#37 (Track setup)"},
		{nil, 42, "", 0, "#42"},
		{&blank, 42, "  ", 0, "#42"},
		{nil, 42, "\x07\t", 0, "#42"},
		{nil, 42, " First \nSecond", 0, "#42 (First)"},
		{nil, 42, "猫犬鳥", 2, "#42 (猫犬…)"},
		{nil, 42, strings.Repeat("x", 81), -1, "#42 (" + strings.Repeat("x", 80) + "…)"},
		{nil, 42, "\x1b[31mFix\x1b[0m", 0, "#42 (Fix)"},
		{&repo, 0, "Fix", 0, ""},
	} {
		if got := FormatGithubItemTitle(tc.repo, tc.number, tc.title, tc.limit); got != tc.want {
			t.Errorf("title %q: got %q, want %q", tc.title, got, tc.want)
		}
	}
}
