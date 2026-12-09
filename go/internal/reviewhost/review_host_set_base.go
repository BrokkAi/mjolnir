// Port of mj-review-host/src/review_host/set_base.rs.

package reviewhost

import (
	"context"
	"fmt"

	"github.com/BrokkAi/acp-go/jsonvalue"
	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
)

func (s *HostState) SetPushBase(sessionID string, commit string, path *string, reply *async.OneshotSender[async.Result[any]]) {
	if refusal := s.PushOperationRefusal(sessionID); refusal != nil {
		reply.Send(async.Result[any]{Err: StartRefusal(*refusal)})
		return
	}
	s.SpawnOperation(sessionID, reply, "baseline update",
		func(ctx context.Context, control sessionruntime.SessionManagerControl, link OperationLink, owner string) (any, error) {
			return runSetBase(ctx, control, link, owner, commit, path)
		})
}

func runSetBase(ctx context.Context, control sessionruntime.SessionManagerControl, link OperationLink, sessionID string, commit string, path *string) (any, error) {
	protocol, err := SessionProtocol(ctx, control, sessionID)
	if err != nil {
		return nil, err
	}
	if protocol < core.RelayReviewBaseProtocol {
		return nil, StartRefusal("this session's worker is older than set_baseline; restart the session, then call it again")
	}
	// The worker names the repository the way it resolves it for the move, so
	// the roots the host reserves are the ones the move changes. A worker that
	// cannot resolve without a capture runs the move alone.
	var root *string
	if ConcurrentReviews(protocol) {
		named := "."
		if path != nil {
			named = *path
		}
		resolved, err := ResolveRoots(ctx, control, sessionID, []string{named})
		if err != nil {
			return nil, err
		}
		if len(resolved) > 0 {
			root = &resolved[0]
		}
	}
	if _, err := link.Ask(ctx, OperationRequestReserveBase{Protocol: protocol, Root: root}); err != nil {
		return nil, err
	}

	// The move names the root that was reserved, not the path the caller gave:
	// a path can resolve to another worktree between the two requests.
	target := root
	if target == nil {
		target = path
	}
	admission, err := core.UpgradeActivityUnlessDraining("push review baseline")
	if err != nil {
		return nil, StartRefusal(err.Error())
	}
	// ReviewBase lets the next daemon reconcile a ref move if handoff wins.
	admission.Release()
	outcome, err := PushAction(ctx, control, sessionID, client.ReviewerActionSetReviewBase{Path: target, Commit: commit})
	if err != nil {
		return nil, StartRefusal(err.Error())
	}
	base, isBase := outcome.(client.ReviewerOutcomeReviewBaseSet)
	if !isBase {
		return nil, StartRefusal("the worker did not confirm the review base")
	}
	if err := link.AskSaved(ctx, OperationRequestFinishBase{Root: base.Root, Changed: base.Changed, ReviewBase: base.ReviewBase}); err != nil {
		return nil, err
	}
	if !base.Changed {
		return jsonvalue.Object{
			{Key: "accepted", Value: true},
			{Key: "repository", Value: base.Root},
			{Key: "commit", Value: base.Commit},
			{Key: "tree", Value: base.Tree},
			{Key: "message", Value: fmt.Sprintf("The review base already includes later reviewed commit %s.", base.Commit)},
		}, nil
	}
	return jsonvalue.Object{
		{Key: "accepted", Value: true},
		{Key: "repository", Value: base.Root},
		{Key: "commit", Value: base.Commit},
		{Key: "tree", Value: base.Tree},
		{Key: "message", Value: fmt.Sprintf("Later reviews of %s start from commit %s. The declined-findings list is cleared.", base.Root, base.Commit)},
	}, nil
}
