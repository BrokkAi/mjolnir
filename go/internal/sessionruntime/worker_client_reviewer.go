// Port of mj-session-runtime/src/worker_client/reviewer.rs.

package sessionruntime

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"runtime"
	"slices"
	"strings"

	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// ReviewCapture is what a worker captured: the changed repositories and the
// roots whose tracked head commit it found on the remote default branch.
type ReviewCapture struct {
	Repositories []core.RepoDelta
	LandedRoots  []string
}

// CaptureReviewDelta captures committed work, or just the committed trees for an override.
func (c *RelayClient) CaptureReviewDelta(ctx context.Context, role *string, action client.ReviewerActionCaptureDelta) (ReviewCapture, error) {
	if c.protocolVersion < core.RelayPushReviewProtocol {
		return ReviewCapture{}, errors.New("the session's worker predates push review; restart the session")
	}
	if action.Repositories != nil && c.protocolVersion < core.RelayWorktreeReviewProtocol {
		return ReviewCapture{}, errors.New("the session's worker predates worktree review; restart the session")
	}
	scope := core.CaptureScopePushableCommits
	if action.OverrideTreesOnly {
		scope = core.CaptureScopeOverrideTrees
	}
	request, err := c.reviewerRequest(role, core.ReviewerRequestCaptureDelta{
		Baselines:    map[string]string{},
		Scope:        scope,
		Repositories: action.Repositories,
		DefaultBase:  action.DefaultBase,
		ChainHeads:   action.ChainHeads,
	})
	if err != nil {
		return ReviewCapture{}, err
	}
	payload, err := c.CallWithTimeout(ctx, request, reviewCaptureTimeout)
	if err != nil {
		return ReviewCapture{}, err
	}
	if delta, ok := payload.(core.RelayResponsePayloadReviewDelta); ok {
		return ReviewCapture{Repositories: delta.Repositories, LandedRoots: delta.LandedRoots}, nil
	}
	return ReviewCapture{}, errors.New("relay returned an unexpected review capture response")
}

// reviewedTrees is trees as the wire holds them: a (tree, commit) pair per
// repository.
func reviewedTrees(trees map[string]ReviewedTree) map[string][2]string {
	wire := make(map[string][2]string, len(trees))
	for path, tree := range trees {
		wire[path] = [2]string{tree.Tree, tree.Commit}
	}
	return wire
}

func (c *RelayClient) RecordReviewed(ctx context.Context, role *string, trees map[string]ReviewedTree, stacked map[string]string) error {
	request, err := c.reviewerRequest(role, core.ReviewerRequestRecordReviewed{Trees: reviewedTrees(trees), Stacked: stacked})
	if err != nil {
		return err
	}
	payload, err := c.CallWithTimeout(ctx, request, reviewCaptureTimeout)
	if err != nil {
		return err
	}
	if _, ok := payload.(core.RelayResponsePayloadReviewBaselineAdvanced); ok {
		return nil
	}
	return errors.New("relay returned an unexpected reviewed-tree response")
}

// ReviewedTree is a repository's reviewed tree and commit ids (Rust's
// `(String, String)`).
type ReviewedTree struct {
	Tree   string
	Commit string
}

// RecordOverridden records trees as overridden: a push of them is allowed,
// but they do not become the base of the next push review.
func (c *RelayClient) RecordOverridden(ctx context.Context, role *string, trees map[string]ReviewedTree, stacked map[string]string) error {
	request, err := c.reviewerRequest(role, core.ReviewerRequestRecordOverridden{Trees: reviewedTrees(trees), Stacked: stacked})
	if err != nil {
		return err
	}
	if !core.RelayRequestSupportedAt(request, c.protocolVersion) {
		return errors.New("the session's worker predates overridden-tree records; restart the session")
	}
	payload, err := c.CallWithTimeout(ctx, request, reviewCaptureTimeout)
	if err != nil {
		return err
	}
	if _, ok := payload.(core.RelayResponsePayloadReviewBaselineAdvanced); ok {
		return nil
	}
	return errors.New("relay returned an unexpected overridden-tree response")
}

// ReviewBase is the base a push review now compares against: the repository
// path, the commit, the tree and whether the base changed (Rust's
// `(PathBuf, String, String, bool)`).
type ReviewBase struct {
	Path    string
	Commit  string
	Tree    string
	Changed bool
}

// SetReviewBase makes a reviewed or overridden commit the base of the next
// push review.
func (c *RelayClient) SetReviewBase(ctx context.Context, role *string, path *string, commit string) (ReviewBase, error) {
	request, err := c.reviewerRequest(role, core.ReviewerRequestSetReviewBase{Path: path, Commit: commit})
	if err != nil {
		return ReviewBase{}, err
	}
	if !core.RelayRequestSupportedAt(request, c.protocolVersion) {
		return ReviewBase{}, errors.New("the session's worker predates set_baseline; restart the session")
	}
	payload, err := c.CallWithTimeout(ctx, request, reviewCaptureTimeout)
	if err != nil {
		return ReviewBase{}, err
	}
	if set, ok := payload.(core.RelayResponsePayloadReviewBaseSet); ok {
		return ReviewBase{Path: set.Root, Commit: set.Commit, Tree: set.Tree, Changed: set.Changed}, nil
	}
	return ReviewBase{}, errors.New("relay returned an unexpected review base response")
}

// ResolveRepositories names the repository roots paths select, with no
// capture and no ref written.
func (c *RelayClient) ResolveRepositories(ctx context.Context, role *string, paths []string) ([]string, error) {
	request, err := c.reviewerRequest(role, core.ReviewerRequestResolveRepositories{Paths: paths})
	if err != nil {
		return nil, err
	}
	if !core.RelayRequestSupportedAt(request, c.protocolVersion) {
		return nil, errors.New("the session's worker cannot resolve repositories; restart the session")
	}
	payload, err := c.CallWithTimeout(ctx, request, reviewCaptureTimeout)
	if err != nil {
		return nil, err
	}
	if repositories, ok := payload.(core.RelayResponsePayloadReviewRepositories); ok {
		return repositories.Roots, nil
	}
	return nil, errors.New("relay returned an unexpected repository resolution response")
}

// reviewerRequest wraps a reviewer action, refusing it on a worker too old to
// know what a reviewer is rather than sending a method it would reject as
// unknown.
func (c *RelayClient) reviewerRequest(role *string, request core.ReviewerRequest) (core.RelayRequest, error) {
	return core.RelayRequestReviewer{Role: role, Request: request}, nil
}

// RespondElicitation answers an ACP form over the live relay connection.
// User-entered content is intentionally excluded from the relay's durable
// command path.
func (c *RelayClient) RespondElicitation(ctx context.Context, elicitationID string, response core.ElicitationResponse) error {
	payload, err := c.Call(ctx, core.RelayRequestRespondElicitation{ElicitationID: elicitationID, Response: response})
	if err != nil {
		return elicitationRefusal(err)
	}
	if resolved, ok := payload.(core.RelayResponsePayloadElicitationResolved); ok {
		if resolved.ElicitationID == elicitationID {
			return nil
		}
		return fmt.Errorf("relay resolved elicitation %s, expected %s", core.RustDebugString(resolved.ElicitationID), core.RustDebugString(elicitationID))
	}
	return errors.New("relay returned an unexpected elicitation response")
}

// elicitationRefusal words the worker's typed refusals of an answer for the
// person who gave it. Any other error is unchanged.
func elicitationRefusal(err error) error {
	if elicitationHadEnded(err) {
		return core.RefusalPreconditionf("This question was already answered or has ended.").WithCode(client.ElicitationNotPendingCode).Wrap(err)
	}
	var rejected *RelayRejected
	if errors.As(err, &rejected) {
		if changed, ok := rejected.Err.Detail.(core.RelayErrorDetailTurnChanged); ok {
			return core.RefusalPreconditionMsg(core.TurnChanged(changed).Words()).Wrap(err)
		}
	}
	return err
}

// elicitationHadEnded is whether the worker refused an answer because the
// elicitation was no longer pending. The worker says so in the error's
// detail; a worker from before that detail says it only in its message, and
// that one sentence of an older worker is read here, the single place that
// turns it into the typed fact.
func elicitationHadEnded(err error) bool {
	var rejected *RelayRejected
	if !errors.As(err, &rejected) {
		return false
	}
	if _, ended := rejected.Err.Detail.(core.RelayErrorDetailElicitationNotPending); ended {
		return true
	}
	return rejected.Err.Detail == nil && rejected.Err.Code == core.RelayErrorCodeInvalidState &&
		strings.HasSuffix(rejected.Err.Message, " is no longer pending")
}

// StopBackgroundTask asks the live worker to stop one process-local
// background task.
func (c *RelayClient) StopBackgroundTask(ctx context.Context, backgroundTaskID string, ifIdle *core.StopBackgroundTaskIfIdle) error {
	payload, err := c.Call(ctx, core.RelayRequestStopBackgroundTask{IfIdle: ifIdle, BackgroundTaskID: backgroundTaskID})
	if err != nil {
		return err
	}
	if stopped, ok := payload.(core.RelayResponsePayloadBackgroundTaskStopRequested); ok {
		if stopped.BackgroundTaskID == backgroundTaskID {
			return nil
		}
		return fmt.Errorf("relay stopped background task %s, expected %s", core.RustDebugString(stopped.BackgroundTaskID), core.RustDebugString(backgroundTaskID))
	}
	return errors.New("relay returned an unexpected background task stop response")
}

// WaitForChange waits until the worker's latest event or state digest differs
// from these, or this connection's sub-agent queue has unpolled changes, or
// `core.RelayChangeWaitBound` passes. Protocol 58. The timeout adds the
// ordinary request time to the worker's hold.
func (c *RelayClient) WaitForChange(ctx context.Context, afterOrdinal uint64, stateDigest *string) (ObservedChange, error) {
	payload, err := c.CallWithTimeout(ctx, core.RelayRequestWaitForChange{AfterOrdinal: afterOrdinal, StateDigest: stateDigest},
		core.RelayChangeWaitBound+c.requestTimeout)
	if err != nil {
		return ObservedChange{}, err
	}
	if observed, ok := payload.(core.RelayResponsePayloadChangeObserved); ok {
		return ObservedChange{
			LatestOrdinal:        observed.LatestOrdinal,
			StateDigest:          observed.StateDigest,
			SubagentQueueChanged: observed.SubagentQueueChanged,
			GuardianQueueChanged: observed.GuardianQueueChanged,
			GitRefsChanged:       observed.GitRefsChanged,
		}, nil
	}
	return ObservedChange{}, errors.New("relay returned an unexpected change-wait response")
}

// ClaimSubagentRequests durably claims queued sub-agent requests before
// executing them. It returns the claimed and the withdrawn request ids.
//
// A claim the worker no longer holds means the request was withdrawn between
// the queue page and this call; the caller must not execute it.
func (c *RelayClient) ClaimSubagentRequests(ctx context.Context, requestIDs []string) (core.RelayResponsePayloadSubagentRequestsClaimed, error) {
	payload, err := c.Call(ctx, core.RelayRequestClaimSubagentRequests{RequestIDs: requestIDs})
	if err != nil {
		return core.RelayResponsePayloadSubagentRequestsClaimed{}, err
	}
	reply, ok := payload.(core.RelayResponsePayloadSubagentRequestsClaimed)
	if !ok {
		return core.RelayResponsePayloadSubagentRequestsClaimed{}, errors.New("relay returned an unexpected sub-agent claim response")
	}
	return reply, nil
}

func (c *RelayClient) SubagentRequests(ctx context.Context) (SubagentQueueSnapshot, error) {
	if c.protocolVersion >= core.RelaySubagentFeedProtocol {
		for {
			var acknowledged *uint64
			if c.subagentAcknowledged != nil {
				previous := *c.subagentAcknowledged
				acknowledged = &previous
			}
			payload, err := c.Call(ctx, core.RelayRequestPollSubagentQueue{Acknowledged: acknowledged})
			if err != nil {
				return SubagentQueueSnapshot{}, err
			}
			queue, ok := payload.(core.RelayResponsePayloadSubagentQueue)
			if !ok {
				return SubagentQueueSnapshot{}, errors.New("relay returned an unexpected sub-agent queue page")
			}
			page := queue.Page
			if c.subagentAcknowledged != nil && page.Sequence <= *c.subagentAcknowledged {
				return SubagentQueueSnapshot{}, errors.New("sub-agent queue page did not advance")
			}
			peerAccepted := make(map[string]struct{}, len(page.PeerAcceptedRequestIDs))
			for _, id := range page.PeerAcceptedRequestIDs {
				peerAccepted[id] = struct{}{}
			}
			if !maps.Equal(peerAccepted, c.subagentPeerAccepted) {
				c.subagentPeerAccepted = peerAccepted
				c.subagentPublication = nil
			}
			if len(page.Changes) > 0 {
				c.subagentPublication = nil
			}
			for _, change := range page.Changes {
				id := change.RequestID()
				if _, retired := change.(core.SubagentQueueChangeRetired); retired {
					delete(c.subagentQueue, id)
				} else {
					c.subagentQueue[id] = change
				}
			}
			sequence := page.Sequence
			c.subagentAcknowledged = &sequence
			if !page.HasMore {
				break
			}
			runtime.Gosched()
		}
		if c.subagentPublication == nil {
			requests := []core.SubagentToolRequest{}
			completions := []core.SubagentCompletion{}
			for _, id := range slices.Sorted(maps.Keys(c.subagentQueue)) {
				switch entry := c.subagentQueue[id].(type) {
				case core.SubagentQueueChangeRequest:
					requests = append(requests, entry.Request)
				case core.SubagentQueueChangeCompleted:
					completions = append(completions, entry.Completion)
				case core.SubagentQueueChangeRetired:
					panic("retirement removes the entry")
				}
			}
			c.subagentPublication = &SubagentQueueSnapshot{
				Requests:     core.NewSharedSnapshot(requests),
				Completions:  core.NewSharedSnapshot(completions),
				PeerAccepted: core.NewSharedSnapshot(maps.Clone(c.subagentPeerAccepted)),
			}
		}
		return *c.subagentPublication, nil
	}
	request := core.RelayRequestSubagentRequests{}
	if !core.RelayRequestSupportedAt(request, c.protocolVersion) {
		return SubagentQueueSnapshot{}, nil
	}
	payload, err := c.Call(ctx, request)
	if err != nil {
		// The worker refuses this only while its harness preparation is
		// pending or has failed. The harness and its MCP server are not
		// running then, so no request can exist. Failing here would make the
		// session unsyncable, and so impossible to suspend or close; the
		// preparation failure stays visible in the worker's state.
		var rejected *RelayRejected
		if errors.As(err, &rejected) && rejected.Err.Code == core.RelayErrorCodeInvalidState {
			return SubagentQueueSnapshot{}, nil
		}
		return SubagentQueueSnapshot{}, err
	}
	reply, ok := payload.(core.RelayResponsePayloadSubagentRequests)
	if !ok {
		return SubagentQueueSnapshot{}, errors.New("relay returned an unexpected sub-agent request response")
	}
	completions := make([]core.SubagentCompletion, 0, len(reply.Results))
	for i := range reply.Results {
		completions = append(completions, core.SubagentCompletionFrom(&reply.Results[i]))
	}
	changed := c.subagentPublication == nil ||
		!core.ValueEqual(*c.subagentPublication.Requests.Get(), reply.Requests) ||
		!core.ValueEqual(*c.subagentPublication.Completions.Get(), completions) ||
		len(*c.subagentPublication.PeerAccepted.Get()) != 0
	if changed {
		c.subagentPublication = &SubagentQueueSnapshot{
			Requests:     core.NewSharedSnapshot(reply.Requests),
			Completions:  core.NewSharedSnapshot(completions),
			PeerAccepted: core.NewSharedSnapshot(map[string]struct{}{}),
		}
	}
	return *c.subagentPublication, nil
}

func (c *RelayClient) SetOperatorAway(ctx context.Context, presence core.OperatorPresence) error {
	if c.protocolVersion < core.RelayOperatorAwayProtocol {
		return nil
	}
	payload, err := c.Call(ctx, core.RelayRequestSetOperatorAway{Away: presence.Away, Revision: presence.Revision})
	if err != nil {
		return err
	}
	if _, ok := payload.(core.RelayResponsePayloadStatus); ok {
		return nil
	}
	return errors.New("relay returned an unexpected operator away response")
}

func (c *RelayClient) SetSubagentAdmission(ctx context.Context, open bool) error {
	request := core.RelayRequestSetSubagentAdmission{Open: open}
	if !core.RelayRequestSupportedAt(request, c.protocolVersion) {
		return errors.New("source worker does not support safe in-place sub-agent draining; update or restart the session worker, then retry Move")
	}
	payload, err := c.Call(ctx, request)
	if err != nil {
		return err
	}
	if changed, ok := payload.(core.RelayResponsePayloadSubagentAdmissionChanged); ok {
		if changed.Open == open {
			return nil
		}
		return fmt.Errorf("worker set sub-agent admission to %t, expected %t", changed.Open, open)
	}
	return errors.New("relay returned an unexpected sub-agent admission response")
}

func (c *RelayClient) HoldInPlaceMoveDispatch(ctx context.Context, operationID string, expectedStoreID string) ([]string, error) {
	payload, err := c.Call(ctx, core.RelayRequestHoldInPlaceMoveDispatch{OperationID: operationID, ExpectedStoreID: expectedStoreID})
	if err != nil {
		return nil, err
	}
	if held, ok := payload.(core.RelayResponsePayloadInPlaceMoveDispatchHeld); ok {
		return held.CapturedPendingCommandIDs, nil
	}
	return nil, errors.New("relay returned an unexpected response to HoldInPlaceMoveDispatch")
}

func (c *RelayClient) DiscardHeldMoveCommands(ctx context.Context, operationID string, expectedStoreID string, commandIDs []string) error {
	payload, err := c.Call(ctx, core.RelayRequestDiscardHeldMoveCommands{OperationID: operationID, ExpectedStoreID: expectedStoreID, CommandIDs: commandIDs})
	if err != nil {
		return err
	}
	if _, ok := payload.(core.RelayResponsePayloadHeldMoveCommandsDiscarded); ok {
		return nil
	}
	return errors.New("relay returned an unexpected response to DiscardHeldMoveCommands")
}

func (c *RelayClient) SubmitFront(ctx context.Context, operationID string, expectedStoreID string, commandID string, command core.RelayCommand) error {
	payload, err := c.Call(ctx, core.RelayRequestSubmitFront{
		OperationID:     operationID,
		ExpectedStoreID: expectedStoreID,
		CommandID:       commandID,
		Command:         command,
	})
	if err != nil {
		return err
	}
	if _, ok := payload.(core.RelayResponsePayloadAccepted); ok {
		return nil
	}
	return errors.New("relay returned an unexpected response to SubmitFront")
}

func (c *RelayClient) ReleaseInPlaceMoveDispatch(ctx context.Context, operationID string, expectedStoreID string) error {
	return c.ReleaseInPlaceMoveDispatchChecked(ctx, operationID, expectedStoreID, nil)
}

func (c *RelayClient) ReleaseInPlaceMoveDispatchChecked(ctx context.Context, operationID string, expectedStoreID string, expectedHarnessRestarted *bool) error {
	payload, err := c.Call(ctx, core.RelayRequestReleaseInPlaceMoveDispatch{
		ExpectedHarnessRestarted: expectedHarnessRestarted,
		OperationID:              operationID,
		ExpectedStoreID:          expectedStoreID,
	})
	if err != nil {
		return err
	}
	if _, ok := payload.(core.RelayResponsePayloadInPlaceMoveDispatchReleased); ok {
		return nil
	}
	return errors.New("relay returned an unexpected response to ReleaseInPlaceMoveDispatch")
}

func (c *RelayClient) RestartHarnessInPlace(ctx context.Context, request core.RelayRequestRestartHarnessInPlace) error {
	payload, err := c.Call(ctx, request)
	if err != nil {
		return err
	}
	if _, ok := payload.(core.RelayResponsePayloadHarnessRestartedInPlace); ok {
		return nil
	}
	return errors.New("relay returned an unexpected response to RestartHarnessInPlace")
}

func (c *RelayClient) CompleteSubagentRequest(ctx context.Context, result core.SubagentToolResult) (bool, error) {
	payload, err := c.Call(ctx, core.RelayRequestCompleteSubagentRequest{Result: result})
	if err != nil {
		return false, err
	}
	return subagentCompletionDelivery(payload)
}

// Detach tells the worker this controller is leaving, then closes the
// connection.
func (c *RelayClient) Detach(ctx context.Context) error {
	// The client is dropped on every path out, as Rust's `detach(self)` drops
	// it: a child still held then is reaped by Close.
	defer c.Close()
	// An abandoned exchange (a dropped memory transfer, an unexpected
	// response) has already closed stdin; the proxy still needs reaping.
	if c.input != nil {
		input := c.input
		c.input = nil
		if err := input.Close(); err != nil {
			return fmt.Errorf("close relay proxy stdin: %w", err)
		}
	}
	child := c.child
	c.child = nil
	if child == nil {
		return errors.New("connected relay owns proxy child")
	}
	waitCtx, cancel := context.WithTimeout(ctx, relayProxyDetachGrace)
	_, err := child.Wait(waitCtx)
	timedOut := waitCtx.Err() != nil && err != nil
	cancel()
	switch {
	case err == nil:
	case !timedOut:
		child.Close()
		return fmt.Errorf("wait for relay proxy: %w", err)
	default:
		if killErr := child.StartKill(); killErr != nil {
			if exit, _ := child.TryWait(); exit == nil {
				err := fmt.Errorf("stop relay proxy: %w", killErr)
				slog.Warn("could not stop relay proxy after detach timeout", "session_id", c.sessionID, "operation", "detach", "error", err.Error())
				child.Close()
				return err
			}
		}
		if _, err := child.Wait(ctx); err != nil {
			slog.Warn("could not reap relay proxy after stopping it", "session_id", c.sessionID, "operation", "detach", "error", err.Error())
		}
	}
	child.Close()
	return nil
}

func subagentCompletionDelivery(payload core.RelayResponsePayload) (bool, error) {
	switch payload := payload.(type) {
	// Old workers return the original unit response. Treat it as delivered:
	// they cannot tell us that their local wait timed out.
	case core.RelayResponsePayloadSubagentRequestCompleted:
		return true, nil
	case core.RelayResponsePayloadSubagentRequestCompletedWithDelivery:
		return payload.DeliveredToWaiter, nil
	default:
		return false, errors.New("relay returned an unexpected sub-agent completion response")
	}
}

// ObservedChange is what a worker reported from WaitForChange.
type ObservedChange struct {
	LatestOrdinal        uint64
	StateDigest          string
	SubagentQueueChanged bool
	GuardianQueueChanged bool
	GitRefsChanged       bool
}
