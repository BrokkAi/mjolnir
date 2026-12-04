// Port of the tests in mj-core/src/github_reference.rs.

package core

import (
	"slices"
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
