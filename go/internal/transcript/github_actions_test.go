// Port of the tests in mj-transcript/src/github_actions.rs.

package transcript

import (
	"encoding/json"
	"reflect"
	"testing"

	acp "github.com/BrokkAi/acp-go/schema/unstable"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

func githubActionsCall(id, title string, status acp.ToolCallStatus, input, output any) *acp.ToolCall {
	call := &acp.ToolCall{ToolCallID: acp.ToolCallId(id), Title: title, Status: &status}
	if input != nil {
		call.RawInput = transcriptTestJSON(input)
	}
	if output != nil {
		call.RawOutput = transcriptTestJSON(output)
	}
	return call
}

func githubActionsRun(command string, output any) ToolGithubActions {
	call := githubActionsCall("test", "shell", acp.ToolCallStatusCompleted, map[string]any{"command": command}, output)
	return ExtractGithubToolActions(call, nil, &[2]string{"Default", "Repo"})
}

func githubAction(kind GithubActionKind, owner, repo string, number uint64, id *int64) DetectedGithubAction {
	return DetectedGithubAction{Kind: kind, Owner: owner, Repo: repo, Number: number, GithubEventID: id}
}

func githubID(id int64) *int64 { return &id }

func githubExpectActions(t *testing.T, label string, got ToolGithubActions, want ...DetectedGithubAction) {
	t.Helper()
	if !reflect.DeepEqual(got.Actions, want) {
		t.Fatalf("%s: actions %+v, want %+v", label, got.Actions, want)
	}
}

func TestCreatesCommentsAndReviewsFromShellCommands(t *testing.T) {
	for _, command := range []string{
		"gh pr create",
		"gh issue create",
		"bash -lc 'cd /tmp && GH_REPO=O/R /usr/bin/gh pr create'",
		"gh api -X POST repos/o/r/issues",
		"curl -d '{}' https://api.github.com/repos/o/r/pulls",
	} {
		got := githubActionsRun(command, map[string]any{"output": "https://github.com/O/R/pull/12"})
		githubExpectActions(t, command, got, githubAction(GithubActionKindCreate, "o", "r", 12, nil))
	}
	for _, command := range []string{
		"gh pr comment 12 -R o/r -b hello",
		"gh issue comment 12 -R o/r",
		"gh pr review 12 -R o/r",
		"gh api -f body=hi repos/o/r/issues/12/comments",
		"curl --json '{}' https://api.github.com/repos/o/r/pulls/12/reviews",
	} {
		got := githubActionsRun(command, map[string]any{"id": 99})
		githubExpectActions(t, command, got, githubAction(GithubActionKindComment, "o", "r", 12, githubID(99)))
	}
	githubExpectActions(t, "gh pr review 7", githubActionsRun("gh pr review 7", map[string]any{}),
		githubAction(GithubActionKindComment, "default", "repo", 7, nil))
	githubExpectActions(t, "gh pr comment",
		githubActionsRun("gh pr comment", map[string]any{"output": "https://github.com/o/r/pull/9#issuecomment-123"}),
		githubAction(GithubActionKindComment, "o", "r", 9, githubID(123)))
}

func TestEndpointsGraphqlAndJSONFallback(t *testing.T) {
	githubExpectActions(t, "placeholder create",
		githubActionsRun("gh api -X POST 'repos/{owner}/{repo}/issues'", map[string]any{"number": 14}),
		githubAction(GithubActionKindCreate, "default", "repo", 14, nil))
	githubExpectActions(t, "placeholder reply",
		githubActionsRun("gh api -X POST repos/:owner/:repo/pulls/7/comments/9/replies", map[string]any{"id": 18}),
		githubAction(GithubActionKindComment, "default", "repo", 7, githubID(18)))
	githubExpectActions(t, "graphql create",
		githubActionsRun("gh api graphql -f query='mutation { createIssue(input: {}) { issue { number } } }'",
			map[string]any{"url": "https://github.com/o/r/issues/3"}),
		githubAction(GithubActionKindCreate, "o", "r", 3, nil))
	githubExpectActions(t, "graphql review",
		githubActionsRun("gh api graphql -f query='mutation { addPullRequestReview(input: {}) { id } }'",
			map[string]any{"url": "https://github.com/o/r/pull/8#pullrequestreview-33"}),
		githubAction(GithubActionKindComment, "o", "r", 8, githubID(33)))
}

func TestMcpNamesAndInputFallback(t *testing.T) {
	for _, entry := range []struct {
		name string
		kind GithubActionKind
	}{
		{"mcp__github__create_issue", GithubActionKindCreate},
		{"github__create_pull_request", GithubActionKindCreate},
		{"github__add_issue_comment", GithubActionKindComment},
		{"github__create_pull_request_review", GithubActionKindComment},
		{"github__add_pull_request_review_comment", GithubActionKindComment},
		{"github__add_comment_to_pending_review", GithubActionKindComment},
		{"github__create_and_submit_pull_request_review", GithubActionKindComment},
		{"github__create_issue_comment", GithubActionKindComment},
	} {
		call := githubActionsCall("test", "mcp", acp.ToolCallStatusCompleted,
			map[string]any{"owner": "O", "repo": "R", "number": 12}, map[string]any{"number": 12, "id": 55})
		name := entry.name
		call.Name = &name
		var id *int64
		if entry.kind == GithubActionKindComment {
			id = githubID(55)
		}
		githubExpectActions(t, entry.name, ExtractGithubToolActions(call, nil, nil),
			githubAction(entry.kind, "o", "r", 12, id))
	}
}

// Hard-won: projected numeric arguments were dropped by the Bash AST reader.
func TestProjectedEmptyOutputKeepsNumericCommentTargets(t *testing.T) {
	for _, command := range []string{
		"gh issue comment 77 -R acme/backend --body hello",
		"gh pr comment 77 -R acme/backend --body hello",
		"gh pr review 77 -R acme/backend --approve",
		"gh api -X POST repos/acme/backend/issues/77/comments",
		"curl -X POST https://api.github.com/repos/acme/backend/pulls/77/reviews",
	} {
		var call acp.ToolCall
		if err := json.Unmarshal(transcriptTestJSON(map[string]any{
			"toolCallId": "call-1", "title": "Run command", "kind": "execute",
			"status": "completed", "content": []any{}, "rawInput": map[string]any{"command": command},
		}), &call); err != nil {
			t.Fatal(err)
		}
		githubExpectActions(t, command, ExtractGithubToolActions(&call, nil, nil),
			githubAction(GithubActionKindComment, "acme", "backend", 77, nil))
	}
	call := githubActionsCall("title-only", "gh pr review 77 -R acme/backend", acp.ToolCallStatusCompleted, nil, nil)
	githubExpectActions(t, "title only", ExtractGithubToolActions(call, nil, nil),
		githubAction(GithubActionKindComment, "acme", "backend", 77, nil))
}

func TestArgvTerminalExitAndCompoundDeduplication(t *testing.T) {
	call := githubActionsCall("test", "shell", acp.ToolCallStatusCompleted,
		map[string]any{"command": []string{"bash", "-lc", "cd /tmp && GH_REPO=O/R gh pr review 8"}}, map[string]any{})
	githubExpectActions(t, "argv", ExtractGithubToolActions(call, nil, nil),
		githubAction(GithubActionKindComment, "o", "r", 8, nil))
	exitCode := uint32(1)
	terminal := core.TerminalOutputRecord{
		TerminalID: "one",
		Output:     core.NewPackedText(""),
		Truncated:  false,
		ExitCode:   &exitCode,
		Signal:     nil,
	}
	if got := ExtractGithubToolActions(call, []core.TerminalOutputRecord{terminal}, nil); !reflect.DeepEqual(got, ToolGithubActions{}) {
		t.Fatalf("failed terminal: %+v", got)
	}
	result := githubActionsRun("gh pr comment 8 -R o/r; gh pr create -R o/r",
		map[string]any{"output": "https://github.com/o/r/pull/8#issuecomment-22"})
	githubExpectActions(t, "compound", result, githubAction(GithubActionKindCreate, "o", "r", 8, githubID(22)))
	read := githubActionsCall("test", "mcp", acp.ToolCallStatusCompleted, nil,
		map[string]any{"url": "https://github.com/o/r/issues/8"})
	readName := "github__get_issue"
	read.Name = &readName
	if got := ExtractGithubToolActions(read, nil, nil); !reflect.DeepEqual(got, ToolGithubActions{}) {
		t.Fatalf("read-only MCP: %+v", got)
	}
}

func TestFailuresReadOnlyAndOpaqueOutputs(t *testing.T) {
	url := map[string]any{"output": "https://github.com/o/r/issues/5"}
	for _, command := range []string{
		"gh pr create --dry-run",
		"gh issue create --help",
		"gh pr comment --web",
		"gh pr view 5",
		"gh issue list",
		"gh api repos/o/r/issues/5",
		"curl https://api.github.com/repos/o/r/issues/5",
		"git status",
		"jq .",
	} {
		if got := githubActionsRun(command, url); !reflect.DeepEqual(got, ToolGithubActions{}) {
			t.Fatalf("%s: %+v", command, got)
		}
	}
	got := githubActionsRun("custom-script", url)
	if want := []OpaqueGithubURLCandidate{{Owner: "o", Repo: "r", Number: 5}}; !reflect.DeepEqual(got.OpaqueCandidates, want) {
		t.Fatalf("opaque candidates %+v", got.OpaqueCandidates)
	}
	for _, status := range []acp.ToolCallStatus{acp.ToolCallStatusPending, acp.ToolCallStatusInProgress, acp.ToolCallStatusFailed} {
		call := githubActionsCall("test", "shell", status, map[string]any{"command": "gh pr create"}, url)
		if got := ExtractGithubToolActions(call, nil, nil); !reflect.DeepEqual(got, ToolGithubActions{}) {
			t.Fatalf("%s: %+v", status, got)
		}
	}
}
