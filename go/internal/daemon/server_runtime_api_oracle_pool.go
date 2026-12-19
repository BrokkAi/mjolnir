package daemon

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"sync"

	"github.com/BrokkAi/acp-go/jsonvalue"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/server"
	"github.com/BrokkAi/mjolnir/go/internal/sessiontypes"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

func (a *ApiBackend) askOraclePool(ctx context.Context, owner, profile string, request *core.SubagentToolRequest, question string, choices []core.SubagentChoice) (any, error) {
	type opened struct {
		round   store.OraclePoolRound
		created bool
	}
	result, err := oraclePoolStore(ctx, "open oracle pool round", func() (opened, error) {
		round, created, err := store.OpenOraclePoolRound(owner, request.RequestID, choices)
		return opened{round, created}, err
	})
	if err != nil {
		return nil, err
	}
	round := result.round
	contextLost := false
	if round.DeliveredEventKey == nil {
		type dispatchResult struct {
			lost bool
			err  error
		}
		results := make([]dispatchResult, len(round.Members))
		var pending sync.WaitGroup
		for index, member := range round.Members {
			if member.OutcomeJSON != nil {
				continue
			}
			pending.Go(func() {
				lost, dispatchErr := a.dispatchPoolMember(ctx, owner, profile, request, question, member)
				results[index].lost = lost
				var alreadySettled store.OraclePoolMemberSettled
				if dispatchErr == nil || errors.As(dispatchErr, &alreadySettled) {
					return
				}
				// A retryable failure, including a daemon handoff refusing the
				// send before recording it, keeps the request queued so a later
				// attempt (or the next daemon) sends this member's question.
				var retryable *retryableDelegationError
				if errors.As(dispatchErr, &retryable) || isUpgradeHandoffRefusal(dispatchErr) {
					results[index].err = oraclePoolError(dispatchErr)
					return
				}
				_, results[index].err = oraclePoolStore(ctx, "settle failed oracle pool member", func() (struct{}, error) {
					return struct{}{}, store.SettleOraclePoolMember(member.DispatchKey, core.OraclePoolOutcome{State: "failed", Failure: dispatchErr.Error()})
				})
			})
		}
		pending.Wait()
		var settlementErrors []error
		for _, result := range results {
			contextLost = contextLost || result.lost
			if result.err != nil {
				settlementErrors = append(settlementErrors, result.err)
			}
		}
		if err := errors.Join(settlementErrors...); err != nil {
			return nil, oraclePoolError(fmt.Errorf("oracle pool dispatch: %w", err))
		}
	}
	reply := jsonvalue.Object{
		{Key: "status", Value: "accepted"},
		{Key: "oracles", Value: len(round.Members)},
		{Key: "next_action", Value: fmt.Sprintf("The combined answer from %d oracles arrives later as one Mjolnir message. Do independent work meanwhile; if none remains, end your turn with a brief waiting status.", len(round.Members))},
	}
	if contextLost {
		reply.Set("context_lost", true)
		reply.Set("notice", "An earlier oracle could no longer answer, so its context was lost; a fresh oracle is answering.")
	}
	return reply, nil
}

func (a *ApiBackend) dispatchPoolMember(ctx context.Context, owner, profile string, request *core.SubagentToolRequest, question string, member store.OraclePoolMember) (bool, error) {
	children, err := oraclePoolStore(ctx, "list pooled oracles", func() ([]store.OraclePoolChild, error) { return store.OraclePoolChildren(owner) })
	if err != nil {
		return false, err
	}
	for _, child := range children {
		if child.Relation.RequestKey == member.DispatchKey {
			relation := child.Relation
			category := "oracle"
			if relation.TaskType != nil {
				category = *relation.TaskType
			}
			// Pool registration commits its startup steps with the relation.
			// Recovery preserves those steps, including any fast-mode choice.
			_, err := a.StartSubagent(ctx, sessiontypes.RegisterSubagentRequest{
				SpawnWorktree: relation.SpawnWorktree, Kind: relation.Kind,
				Orchestrator: relation.Orchestrator, ReviewerLaunch: relation.ReviewerLaunch,
				ParentSessionID: relation.ParentSessionID, TaskName: relation.TaskName,
				ProfileID: relation.ProfileID, Model: relation.Model, Effort: relation.Effort,
				WorkingDirectory: relation.WorkingDirectory, InitialPrompt: relation.InitialPrompt,
				RequestKey: relation.RequestKey, Category: category,
			})
			if err != nil {
				return false, err
			}
			_, err = oraclePoolStore(ctx, "bind registered oracle pool member", func() (struct{}, error) {
				return struct{}{}, store.BindOraclePoolMember(member.DispatchKey, child.Relation.ChildSessionID)
			})
			return false, err
		}
	}
	if member.ChildSessionID != nil {
		mailbox, _, accepted, err := parentInputAcceptance(ctx, *member.ChildSessionID, member.DispatchKey)
		if err != nil {
			return false, oraclePoolError(err)
		}
		if mailbox || accepted {
			return false, nil
		}
		if _, err := oraclePoolStore(ctx, "confirm oracle pool member binding", func() (struct{}, error) {
			return struct{}{}, store.BindOraclePoolMember(member.DispatchKey, *member.ChildSessionID)
		}); err != nil {
			return false, err
		}
		_, err = a.deliverToOwnChild(ctx, *member.ChildSessionID, question, member.DispatchKey, request.CreatedAtMs, core.PeerEvidenceFromMailbox(false))
		return false, err
	}
	earlier := false
	for i := len(children) - 1; i >= 0; i-- {
		child := children[i]
		if !reflect.DeepEqual(child.Choice, member.Choice) {
			continue
		}
		earlier = true
		if child.Retired {
			continue
		}
		record, found := a.exports.SessionRecord(child.Relation.ChildSessionID)
		if !found || !record.State.CanReceiveChildWork() {
			continue
		}
		if record.State == core.SessionStateParked && child.OracleInstructionsDigest != core.OracleInstructionsDigest() {
			continue
		}
		_, err := oraclePoolStore(ctx, "bind oracle pool member", func() (struct{}, error) {
			return struct{}{}, store.BindOraclePoolMember(member.DispatchKey, child.Relation.ChildSessionID)
		})
		if err != nil {
			return false, err
		}
		_, err = a.deliverToOwnChild(ctx, child.Relation.ChildSessionID, question, member.DispatchKey, request.CreatedAtMs, core.PeerEvidenceFromMailbox(false))
		return false, err
	}
	if !earlier {
		earlier, err = oraclePoolStore(ctx, "check earlier balance oracle", func() (bool, error) { return store.HasBalanceOracle(owner) })
		if err != nil {
			return false, err
		}
	}
	selection, err := server.ResolveOracleSelection(ctx, a.asSubagentBackend(), profile, []core.SubagentChoice{member.Choice})
	if err != nil {
		return false, errors.New(apiFailureText(err))
	}
	reservation := selection.Reservation
	defer reservation.Release()
	model := selection.Model
	relation, err := a.StartSubagent(ctx, sessiontypes.RegisterSubagentRequest{
		Kind: core.SubagentKindOracle, ParentSessionID: owner, TaskName: "oracle", ProfileID: selection.ProfileID,
		ExpectedHarness: &selection.SelectedHarness, Model: &model, Effort: selection.Effort, FastMode: selection.FastMode, InitialPrompt: question,
		RequestKey: member.DispatchKey, Category: "oracle",
	})
	if err != nil {
		return false, err
	}
	reservation.Commit(relation.ChildSessionID)
	_, err = oraclePoolStore(ctx, "bind new oracle pool member", func() (struct{}, error) {
		return struct{}{}, store.BindOraclePoolMember(member.DispatchKey, relation.ChildSessionID)
	})
	return earlier, err
}
