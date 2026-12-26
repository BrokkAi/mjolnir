// Port of mj-review-host/src/review_host/override_push.rs.

package reviewhost

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"strings"

	"github.com/BrokkAi/acp-go/jsonvalue"
	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"github.com/BrokkAi/mjolnir/go/internal/review"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
)

// maxOverrides is the most findings one `override_review` call may decline.
const maxOverrides = 32

const findingBytes = 2 * 1024

const reasonBytes = 4 * 1024

// noticeOverridesBytes bounds the notice, which lists every override.
const noticeOverridesBytes = 24 * 1024

// validatedOverrides trims and bounds an `override_review` request, or says
// how to fix it (the error text).
func validatedOverrides(overrides []core.ReviewOverride) ([]review.Declined, error) {
	if len(overrides) == 0 {
		return nil, errors.New("override_review needs at least one finding with a reason")
	}
	if len(overrides) > maxOverrides {
		return nil, errors.New("override_review takes at most 32 findings; group related findings into one entry")
	}
	validated := make([]review.Declined, 0, len(overrides))
	for _, entry := range overrides {
		finding := strings.TrimSpace(entry.Finding)
		reason := strings.TrimSpace(entry.Reason)
		switch {
		case finding == "":
			return nil, errors.New("every override_review entry needs the finding it declines")
		case reason == "":
			return nil, errors.New("every override_review entry needs a reason")
		}
		validated = append(validated, review.Declined{
			Finding: review.BoundTailOf(finding, findingBytes, "…[finding truncated]…"),
			Reason:  review.BoundTailOf(reason, reasonBytes, "…[override reason truncated]…"),
		})
	}
	return validated, nil
}

func (s *HostState) OverridePush(sessionID string, path *string, overrides []core.ReviewOverride, reply *async.OneshotSender[async.Result[any]]) {
	validated, invalid := validatedOverrides(overrides)
	refusal := s.PushOperationRefusal(sessionID)
	if refusal == nil && invalid != nil {
		message := invalid.Error()
		refusal = &message
	}
	if refusal != nil {
		reply.Send(async.Result[any]{Err: StartRefusal(*refusal)})
		return
	}
	environment := s.Environment
	s.SpawnOperation(sessionID, reply, "override",
		func(ctx context.Context, control sessionruntime.SessionManagerControl, link OperationLink, owner string) (any, error) {
			return runOverride(ctx, control, environment, link, owner, path, validated)
		})
}

func runOverride(ctx context.Context, control sessionruntime.SessionManagerControl, environment ReviewEnvironment, link OperationLink, sessionID string, path *string, declined []review.Declined) (any, error) {
	protocol, err := SessionProtocol(ctx, control, sessionID)
	if err != nil {
		return nil, err
	}
	// An explicit path is resolved to its root before the host selects the
	// verdict; without one the host selects the only outstanding verdict.
	var roots *[]string
	switch {
	case path != nil && ConcurrentReviews(protocol):
		resolved, err := ResolveRoots(ctx, control, sessionID, []string{*path})
		if err != nil {
			return nil, err
		}
		roots = &resolved
	case path != nil:
		return nil, StartRefusal("this session's worker is older than override_review's path argument; restart the session, or call override_review without a path")
	}
	answer, err := link.Ask(ctx, OperationRequestReserveOverride{Protocol: protocol, Roots: roots})
	if err != nil {
		return nil, err
	}
	reserved, isReserved := answer.(OperationAnswerReserved)
	if !isReserved || reserved.Findings == nil {
		return nil, StartRefusal("the review host did not select a findings verdict")
	}
	findings := *reserved.Findings
	deltas, err := captureOverriddenTrees(ctx, control, sessionID, protocol, &findings)
	if err != nil {
		return nil, err
	}

	// Continuation lines cannot impersonate a field or section boundary.
	listed := review.DeclinedNotice(declined, noticeOverridesBytes)
	repositories := make([]review.OverriddenRepository, 0, len(deltas))
	for _, delta := range deltas {
		base, head := "?", "?"
		if recorded, held := findings.BaseCommits[delta.Root]; held {
			base = recorded
		} else if delta.BaseCommit != nil {
			base = *delta.BaseCommit
		}
		if delta.HeadCommit != nil {
			head = *delta.HeadCommit
		}
		repositories = append(repositories, review.OverriddenRepository{Root: delta.Root, BaseCommit: base, HeadCommit: head, Tree: delta.CurrentTree})
	}
	// One sentence, the data between its headings as arguments: the
	// findings, the synthesis and the repositories are what the reviewers and
	// git wrote.
	notice := l10n.Msg("Before-push review override requested by the agent. The agent declined to fix these findings:\n%s\nOverridden synthesis (review %s):\n%s\nRepositories:\n%s",
		listed, review.BoundTailOf(findings.ReviewID, 512, "…[review id truncated]…").Words(),
		overriddenSynthesis(environment, sessionID, findings).Within(16*1024, l10n.Msg("…[overridden findings truncated]…")),
		review.OverriddenRepositories(repositories, 8*1024))
	handle, err := control.Session(ctx, sessionID)
	if err != nil {
		return nil, StartRefusal(err.Error())
	}
	commandID, err := core.NewCommandID("push-review-override-notice")
	if err != nil {
		return nil, StartRefusal(err.Error())
	}
	if _, err := handle.Submit(ctx, commandID, core.RecordNoticeOf(notice)); err != nil {
		return nil, StartRefusal(fmt.Sprintf("could not record override notice: %s", err))
	}

	// Keep pending findings until the worker ref is recorded. A retry can
	// safely repeat either write after a crash. The recaptured heads keep the
	// chain's landing check current when an amend changed only the message.
	headCommits := map[string]string{}
	for _, delta := range deltas {
		if delta.HeadCommit != nil && *delta.HeadCommit != "" {
			headCommits[delta.Root] = *delta.HeadCommit
		} else if pair, held := findings.Trees[delta.Root]; held && pair[1] != "" {
			headCommits[delta.Root] = pair[1]
		}
	}
	overrides := make([]core.ReviewOverride, len(declined))
	for i, entry := range declined {
		overrides[i] = entry.Override()
	}
	if err := link.AskSaved(ctx, OperationRequestDeclineFindings{Overrides: overrides, HeadCommits: headCommits}); err != nil {
		return nil, err
	}

	// A worker that predates overridden records can only write the reviewed
	// ref, which also moves the base of the next review.
	baseMoved := protocol < core.RelayReviewBaseProtocol
	trees := maps.Clone(findings.Trees)
	if len(findings.Stacked) > 0 && protocol < core.RelayStackedReviewProtocol {
		return nil, StartRefusal("this session's worker is older than stacked review receipts; restart the session, then override again")
	}
	stacked := maps.Clone(findings.Stacked)
	var action client.ReviewerAction = client.ReviewerActionRecordOverridden{Trees: trees, Stacked: stacked}
	if baseMoved {
		action = client.ReviewerActionRecordReviewed{Trees: trees, Stacked: stacked}
	}
	if _, err := PushAction(ctx, control, sessionID, action); err != nil {
		return nil, StartRefusal(err.Error())
	}
	if err := link.AskSaved(ctx, OperationRequestFinishOverride{OverrideCount: len(overrides)}); err != nil {
		return nil, err
	}
	for _, root := range sortedRoots(findings.Trees) {
		slog.Info("push review overridden", "session_id", sessionID, "review_id", findings.ReviewID, "root", root, "override_count", len(overrides), "base_moved", baseMoved)
	}
	covered := []any{}
	for _, root := range sortedRoots(findings.Trees) {
		pair := findings.Trees[root]
		covered = append(covered, jsonvalue.Object{
			{Key: "repository", Value: root},
			{Key: "tree", Value: pair[0]},
			{Key: "head_commit", Value: pair[1]},
		})
	}
	message := "The findings are recorded as declined. You may push these commits. The review base is unchanged: later reviews still cover this change and are told not to report the declined findings again. Landing these commits on the remote default branch resets the review chain and declined findings automatically on the next review. To advance the base earlier on an unmerged branch, call set_baseline (named set_review_baseline in sessions started before it was renamed) with a reviewed commit."
	if protocol < core.RelayReviewLandingProtocol {
		message = "The findings are recorded as declined. You may push these commits. The review base is unchanged: later reviews still cover this change and are told not to report the declined findings again. Call set_baseline (named set_review_baseline in sessions started before it was renamed) with a reviewed commit to move the base."
	}
	if protocol < core.RelayReviewBaseProtocol {
		message = "The findings are recorded as declined. You may push these commits. This session's worker is older than this feature, so the review base moved to these commits: later reviews cover only later changes. Restart the session to get the new behaviour."
	}
	return jsonvalue.Object{
		{Key: "accepted", Value: true},
		{Key: "review_id", Value: findings.ReviewID},
		{Key: "repositories", Value: covered},
		{Key: "message", Value: message},
	}, nil
}

// overriddenSynthesis is the synthesis of findings worded for each reader,
// rebuilt from its reviewers' recorded outcomes, which the synthesis is made
// from. A review recorded before reviewers' outcomes held their words, or one
// whose outcomes no longer give the synthesis, is quoted in English.
func overriddenSynthesis(environment ReviewEnvironment, sessionID string, findings core.PushFindingsRecord) l10n.Message {
	english := l10n.Msg("%s", findings.Synthesis)
	roles, err := environment.ReviewerOutcomes(sessionID, findings.ReviewID)
	if err != nil {
		slog.Warn("could not read the overridden review's reports; the override notice quotes its synthesis in English", "session_id", sessionID, "review_id", findings.ReviewID, "error", err)
		return english
	}
	if len(roles) == 0 || slices.ContainsFunc(roles, func(slot core.ReviewerOutcomeSlot) bool { return slot.Outcome == nil }) {
		return english
	}
	if words := review.SynthesisOf(roles); words.English() == findings.Synthesis {
		return words
	}
	return english
}

// captureOverriddenTrees captures the verdict's repositories again and checks
// they still hold the trees the verdict was about.
func captureOverriddenTrees(ctx context.Context, control sessionruntime.SessionManagerControl, sessionID string, protocol uint32, findings *core.PushFindingsRecord) ([]core.RepoDelta, error) {
	var repositories *[]string
	if protocol >= core.RelayWorktreeReviewProtocol {
		roots := sortedRoots(findings.Trees)
		repositories = &roots
	}
	outcome, err := PushAction(ctx, control, sessionID, client.ReviewerActionCaptureDelta{
		Repositories:      repositories,
		OverrideTreesOnly: protocol >= core.RelayOverrideTreesProtocol,
		DefaultBase: protocol < core.RelayOverrideTreesProtocol && len(findings.BaseCommits) == 0 && len(findings.Stacked) == 0 &&
			protocol >= core.RelayStackedReviewProtocol,
	})
	if err != nil {
		return nil, StartRefusal(err.Error())
	}
	captured, isDelta := outcome.(client.ReviewerOutcomeDelta)
	if !isDelta {
		return nil, StartRefusal("the worker did not return a push review capture")
	}
	deltas := captured.Repositories
	roots := map[string]struct{}{}
	changed := false
	for _, delta := range deltas {
		roots[delta.Root] = struct{}{}
		if pair, held := findings.Trees[delta.Root]; !held || pair[0] != delta.CurrentTree {
			changed = true
		}
	}
	if len(deltas) == 0 || len(roots) != len(deltas) || len(roots) != len(findings.Trees) || changed {
		return nil, StartRefusal("HEAD changed since the last verdict; call request_review")
	}
	return deltas, nil
}
