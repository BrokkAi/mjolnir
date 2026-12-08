// Port of the tests in mj-github-watch/src/query.rs.

package githubwatch

import (
	"fmt"
	"reflect"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

func queryTestState(kind core.GithubItemKind, open bool, author string, labels, assignees []string, title, body string) GithubItemState {
	return GithubItemState{
		Kind:      kind,
		Open:      open,
		Author:    author,
		Labels:    labels,
		Assignees: assignees,
		Title:     title,
		Body:      body,
	}
}

func TestGoldenGithubQueryInterpretations(t *testing.T) {
	defaultRepo := &DefaultRepo{Owner: "BrokkAi", Repo: "mjolnir"}
	inputs := []string{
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
	}
	var output strings.Builder
	for _, input := range inputs {
		fmt.Fprintf(&output, "input: %s\n", core.RustDebugString(input))
		query, err := ParseGithubQuery(input, defaultRepo)
		if err != nil {
			fmt.Fprintf(&output, "  error: %s\n", err)
			continue
		}
		normalized := query.Normalized()
		// `sort:` is ignored, so the canonical form drops it.
		canonical := query
		canonical.sortIgnored = nil
		reparsed, err := ParseGithubQuery(normalized, nil)
		if err != nil {
			t.Fatalf("normalized form must parse: %s: %v", normalized, err)
		}
		if !reflect.DeepEqual(reparsed, canonical) {
			t.Fatalf("normalized form must parse back to the same query: %s", normalized)
		}
		if reparsed.Normalized() != normalized {
			t.Fatalf("%s", normalized)
		}
		if reparsed.Interpretation() != canonical.Interpretation() {
			t.Fatalf("%s", normalized)
		}
		fmt.Fprintf(&output, "  normalized: %s\n", normalized)
		fmt.Fprintf(&output, "  interpretation: %s\n", query.Interpretation())
	}
	fmt.Fprintf(&output, "input: \"is:issue\" without a default repository\n")
	_, err := ParseGithubQuery("is:issue", nil)
	if err == nil {
		t.Fatal("a query without a repository was accepted")
	}
	fmt.Fprintf(&output, "  error: %s\n", err)
	core.AssertGolden(t, "testdata", "github-query-interpretations", output.String())
}

func TestGoldenGithubQueryMatches(t *testing.T) {
	issue, pull := core.GithubItemKindIssue, core.GithubItemKindPullRequest
	items := []struct {
		name string
		item GithubItemState
	}{
		{"crash issue", queryTestState(issue, true, "Alice", []string{"Bug", "good first issue"}, []string{"bob"},
			"Crash when resizing", "The window crashes. Stack: panic in layout")},
		{"closed report", queryTestState(issue, false, "carol", []string{"docs"}, nil,
			"Docs typo", "A crash report was filed.")},
		{"bot item", queryTestState(issue, true, "Dependabot[bot]", nil, nil, "Bump deps", "")},
		{"unicode case", queryTestState(issue, true, "dave", nil, nil, "İstanbul trip", "")},
		{"split phrase", queryTestState(pull, true, "alice", nil, []string{"bob", "dave"},
			"Report the crash", "naïve café menu")},
	}
	queries := []string{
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
	}
	var output strings.Builder
	for _, item := range items {
		output.WriteString(item.name + "\t")
	}
	output.WriteString("\n")
	for _, text := range queries {
		query, err := ParseGithubQuery(text, &DefaultRepo{Owner: "o", Repo: "r"})
		if err != nil {
			t.Fatal(err)
		}
		marks := make([]string, len(items))
		for index := range items {
			marks[index] = "-"
			if query.Matches(&items[index].item) {
				marks[index] = "match"
			}
		}
		fmt.Fprintf(&output, "%s: %s\n", core.RustDebugString(text), strings.Join(marks, " | "))
	}
	core.AssertGolden(t, "testdata", "github-query-matches", output.String())
}
