// Port of the tests in mj-transcript/src/github_actions.rs.

package transcript

import (
	"encoding/json"
	"reflect"
	"strings"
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
	var terminals []core.TerminalOutputRecord
	if object, ok := output.(map[string]any); ok {
		if text, ok := object["output"].(string); ok {
			exitCode := uint32(0)
			terminals = append(terminals, core.TerminalOutputRecord{
				TerminalID: "test", Output: core.NewPackedText(text), Truncated: false, ExitCode: &exitCode, Signal: nil,
			})
		}
	}
	return ExtractGithubToolActions(call, terminals, &[2]string{"Default", "Repo"})
}

func githubAction(kind GithubActionKind, owner, repo string, number uint64, id *int64) DetectedGithubAction {
	action := DetectedGithubAction{Kind: kind, Owner: owner, Repo: repo, Number: number, GithubEventID: id}
	if id != nil {
		eventKind := core.GithubEventKindComment
		action.GithubEventKind = &eventKind
	}
	return action
}

func githubTypedAction(owner, repo string, number uint64, id int64, eventKind core.GithubEventKind) DetectedGithubAction {
	result := githubAction(GithubActionKindComment, owner, repo, number, &id)
	result.GithubEventKind = &eventKind
	return result
}

func githubID(id int64) *int64 { return &id }

func githubExpectActions(t *testing.T, label string, got ToolGithubActions, want ...DetectedGithubAction) {
	t.Helper()
	if !reflect.DeepEqual(got.Actions, want) {
		t.Fatalf("%s: actions %+v, want %+v", label, got.Actions, want)
	}
}

// Hard-won: response body links must not become write targets.
func TestWriteTargetsIgnoreBodyLinksAndKeepTypedIDs(t *testing.T) {
	githubExpectActions(t, "comment endpoint",
		githubActionsRun("gh api -X POST repos/acme/repo/issues/1/comments", map[string]any{
			"html_url": "https://github.com/acme/repo/issues/1#issuecomment-55",
			"body":     "see https://github.com/acme/repo/issues/2",
		}),
		githubTypedAction("acme", "repo", 1, 55, core.GithubEventKindComment))

	call := githubActionsCall("test", "mcp", acp.ToolCallStatusCompleted,
		map[string]any{"owner": "acme", "repo": "repo", "issue_number": 1},
		map[string]any{"body": "see https://github.com/acme/repo/issues/2"})
	name := "add_issue_comment"
	call.Name = &name
	githubExpectActions(t, "MCP comment", ExtractGithubToolActions(call, nil, nil),
		githubAction(GithubActionKindComment, "acme", "repo", 1, nil))

	githubExpectActions(t, "create endpoint",
		githubActionsRun("gh api -X POST repos/acme/repo/issues", map[string]any{
			"html_url": "https://github.com/acme/repo/issues/10",
			"body":     "depends on https://github.com/acme/repo/issues/2",
		}),
		githubAction(GithubActionKindCreate, "acme", "repo", 10, nil))

	githubExpectActions(t, "comment body link",
		githubActionsRun("gh pr comment --body 'fixes https://github.com/acme/repo/issues/2'",
			map[string]any{"output": "https://github.com/acme/repo/pull/7#issuecomment-88"}),
		githubTypedAction("acme", "repo", 7, 88, core.GithubEventKindComment))

	for _, entry := range []struct {
		endpoint string
		kind     core.GithubEventKind
	}{
		{"comments", core.GithubEventKindReviewComment},
		{"reviews", core.GithubEventKindReview},
	} {
		githubExpectActions(t, entry.endpoint,
			githubActionsRun("gh api -X POST repos/acme/repo/pulls/7/"+entry.endpoint, map[string]any{"id": 99}),
			githubTypedAction("acme", "repo", 7, 99, entry.kind))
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
		path := "pull"
		if strings.Contains(command, "issue create") || strings.HasSuffix(command, "/issues") {
			path = "issues"
		}
		got := githubActionsRun(command, map[string]any{"output": "https://github.com/O/R/" + path + "/12"})
		githubExpectActions(t, command, got, githubAction(GithubActionKindCreate, "o", "r", 12, nil))
	}
	for _, command := range []string{
		"gh pr comment 12 -R o/r -b hello",
		`./tools/\[local\]/gh pr comment 12 -R o/r`,
		`C:/tools\gh pr comment 12 -R o/r`,
		`~/bin/gh pr comment 12 -R o/r`,
		`\\server\share\bin\gh pr comment 12 -R o/r`,
		`$'/tmp/my\ttools/gh' pr comment 12 -R o/r`,
		"gh issue comment 12 -R o/r",
		"gh pr review 12 -R o/r",
		"gh api -f body=hi repos/o/r/issues/12/comments",
		"curl --json '{}' https://api.github.com/repos/o/r/pulls/12/reviews",
	} {
		got := githubActionsRun(command, map[string]any{"id": 99})
		kind := core.GithubEventKindComment
		if strings.Contains(command, "review") {
			kind = core.GithubEventKindReview
		}
		githubExpectActions(t, command, got, githubTypedAction("o", "r", 12, 99, kind))
	}
	for _, command := range []string{`$runner gh pr comment 12 -R o/r`, `'build\gh' pr comment 12 -R o/r`} {
		githubExpectActions(t, command, githubActionsRun(command, map[string]any{"id": 99}))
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
		githubTypedAction("default", "repo", 7, 18, core.GithubEventKindReviewComment))
	githubExpectActions(t, "graphql create",
		githubActionsRun("gh api graphql -f query='mutation { createIssue(input: {}) { issue { number } } }'",
			map[string]any{"url": "https://github.com/o/r/issues/3"}),
		githubAction(GithubActionKindCreate, "o", "r", 3, nil))
	githubExpectActions(t, "graphql review",
		githubActionsRun("gh api graphql -f query='mutation { addPullRequestReview(input: {}) { id } }'",
			map[string]any{"url": "https://github.com/o/r/pull/8#pullrequestreview-33"}),
		githubTypedAction("o", "r", 8, 33, core.GithubEventKindReview))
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
		want := githubAction(entry.kind, "o", "r", 12, nil)
		if entry.kind == GithubActionKindComment {
			eventKind, _ := githubMCPEventKind(entry.name)
			want = githubTypedAction("o", "r", 12, 55, eventKind)
		}
		githubExpectActions(t, entry.name, ExtractGithubToolActions(call, nil, nil), want)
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
	for _, input := range []any{nil, map[string]any{"command": nil}, map[string]any{"cmd": 42}, map[string]any{"CommandLine": false}} {
		call := githubActionsCall("title-only", "gh pr review 77 -R acme/backend", acp.ToolCallStatusCompleted, input, nil)
		githubExpectActions(t, "title only", ExtractGithubToolActions(call, nil, nil),
			githubAction(GithubActionKindComment, "acme", "backend", 77, nil))
	}
	for _, value := range []any{"", []any{}, []any{"gh", 42}} {
		call := githubActionsCall("invalid-command", "gh pr review 77 -R acme/backend", acp.ToolCallStatusCompleted, map[string]any{"command": value}, nil)
		githubExpectActions(t, "invalid explicit command", ExtractGithubToolActions(call, nil, nil))
	}
}

func TestGithubActionUsesSeparateArguments(t *testing.T) {
	call := githubActionsCall("test", "run_command", acp.ToolCallStatusCompleted,
		map[string]any{"command": "gh", "args": []string{"pr", "comment", "12", "-R", "o/r"}}, map[string]any{"id": 99})
	githubExpectActions(t, "separate args", ExtractGithubToolActions(call, nil, nil),
		githubTypedAction("o", "r", 12, 99, core.GithubEventKindComment))
	if preview := ToolCommandPreview(call); preview == nil || *preview != "gh" {
		t.Fatalf("unexpected saved preview %q", stringValue(preview))
	}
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
	githubExpectActions(t, "compound", result, githubAction(GithubActionKindComment, "o", "r", 8, githubID(22)))
	read := githubActionsCall("test", "mcp", acp.ToolCallStatusCompleted, nil,
		map[string]any{"url": "https://github.com/o/r/issues/8"})
	readName := "github__get_issue"
	read.Name = &readName
	if got := ExtractGithubToolActions(read, nil, nil); !reflect.DeepEqual(got, ToolGithubActions{}) {
		t.Fatalf("read-only MCP: %+v", got)
	}
}

// Hard-won: compound commands can fail after a confirmed GitHub write.
func TestCompoundReceiptsAndInferredRepositories(t *testing.T) {
	githubExpectActions(t, "comment then create",
		githubActionsRun("gh pr comment 8 -R o/r && gh pr create -R o/r",
			map[string]any{"output": "https://github.com/o/r/pull/8#issuecomment-22\nhttps://github.com/o/r/pull/9"}),
		githubAction(GithubActionKindComment, "o", "r", 8, githubID(22)),
		githubAction(GithubActionKindCreate, "o", "r", 9, nil))
	githubExpectActions(t, "other checkout",
		githubActionsRun("cd /other && gh issue comment 42 -b hi",
			map[string]any{"output": "https://github.com/other/repo/issues/42#issuecomment-77"}),
		githubAction(GithubActionKindComment, "other", "repo", 42, githubID(77)))
	for _, entry := range []struct {
		command  string
		output   string
		expected DetectedGithubAction
	}{
		{"gh pr comment 8 -R o/r -b hi && false", "https://github.com/o/r/pull/8#issuecomment-22",
			githubAction(GithubActionKindComment, "o", "r", 8, githubID(22))},
		{"gh pr create -R o/r && cargo test", "https://github.com/o/r/pull/42\ntest failed",
			githubAction(GithubActionKindCreate, "o", "r", 42, nil)},
	} {
		call := githubActionsCall("test", "shell", acp.ToolCallStatusFailed, map[string]any{"command": entry.command}, nil)
		exitCode := uint32(1)
		terminal := core.TerminalOutputRecord{
			TerminalID: "test", Output: core.NewPackedText(entry.output), Truncated: false, ExitCode: &exitCode, Signal: nil,
		}
		githubExpectActions(t, entry.command, ExtractGithubToolActions(call, []core.TerminalOutputRecord{terminal}, nil), entry.expected)
	}
	for _, output := range []string{"", "HTTP 403"} {
		call := githubActionsCall("test", "shell", acp.ToolCallStatusFailed,
			map[string]any{"command": "gh pr comment 8 -R o/r"}, map[string]any{"output": output})
		if got := ExtractGithubToolActions(call, nil, nil); len(got.Actions) != 0 {
			t.Fatalf("%q: actions %+v", output, got.Actions)
		}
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
		"unset GH_REPO; gh issue view 42 --json url",
		`[ -n "$GH_REPO" ] && gh issue view 42 --json url`,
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
	for _, status := range []acp.ToolCallStatus{acp.ToolCallStatusPending, acp.ToolCallStatusInProgress} {
		call := githubActionsCall("test", "shell", status, map[string]any{"command": "gh pr create"}, url)
		if got := ExtractGithubToolActions(call, nil, nil); !reflect.DeepEqual(got, ToolGithubActions{}) {
			t.Fatalf("%s: %+v", status, got)
		}
	}
	// Truncated/unclosed quotes on a partial parse must not panic.
	for _, malformed := range []string{
		`gh issue comment 5 --body "unclosed`,
		`gh issue comment 5 --body 'unclosed`,
		`FOO="unclosed gh issue comment 5`,
	} {
		_ = githubActionsRun(malformed, url)
	}
}
