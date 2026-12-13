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
	result, err := apiBlocking(ctx, "open oracle pool round", func() (opened, error) {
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
				_, results[index].err = apiBlocking(ctx, "settle failed oracle pool member", func() (struct{}, error) {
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
			return nil, err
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
	if member.ChildSessionID != nil {
		mailbox, _, accepted, err := parentInputAcceptance(ctx, *member.ChildSessionID, member.DispatchKey)
		if err != nil {
			return false, err
		}
		if mailbox || accepted {
			return false, nil
		}
	}
	children, err := apiBlocking(ctx, "list pooled oracles", func() ([]store.OraclePoolChild, error) { return store.OraclePoolChildren(owner) })
	if err != nil {
		return false, err
	}
	for _, child := range children {
		if child.Relation.RequestKey == member.DispatchKey {
			_, err := apiBlocking(ctx, "bind registered oracle pool member", func() (struct{}, error) {
				return struct{}{}, store.BindOraclePoolMember(member.DispatchKey, child.Relation.ChildSessionID)
			})
			return false, err
		}
	}
	if member.ChildSessionID != nil {
		if _, err := apiBlocking(ctx, "confirm oracle pool member binding", func() (struct{}, error) {
			return struct{}{}, store.BindOraclePoolMember(member.DispatchKey, *member.ChildSessionID)
		}); err != nil {
			return false, err
		}
		_, err := a.deliverToOwnChild(ctx, *member.ChildSessionID, question, member.DispatchKey, request.CreatedAtMs, core.PeerEvidenceFromMailbox(false))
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
		if record, found := a.exports.SessionRecord(child.Relation.ChildSessionID); !found || !record.State.CanReceiveChildWork() {
			continue
		}
		_, err := apiBlocking(ctx, "bind oracle pool member", func() (struct{}, error) {
			return struct{}{}, store.BindOraclePoolMember(member.DispatchKey, child.Relation.ChildSessionID)
		})
		if err != nil {
			return false, err
		}
		_, err = a.deliverToOwnChild(ctx, child.Relation.ChildSessionID, question, member.DispatchKey, request.CreatedAtMs, core.PeerEvidenceFromMailbox(false))
		return false, err
	}
	if !earlier {
		earlier, err = apiBlocking(ctx, "check earlier balance oracle", func() (bool, error) { return store.HasBalanceOracle(owner) })
		if err != nil {
			return false, err
		}
	}
	selection, err := server.ResolveOracleSelection(ctx, a.asSubagentBackend(), profile, []core.SubagentChoice{member.Choice})
	if err != nil {
		return earlier, errors.New(apiFailureText(err))
	}
	reservation := selection.Reservation
	defer reservation.Release()
	model := selection.Model
	relation, err := a.StartSubagent(ctx, sessiontypes.RegisterSubagentRequest{
		Kind: core.SubagentKindOracle, ParentSessionID: owner, TaskName: "oracle", ProfileID: selection.ProfileID,
		Model: &model, Effort: selection.Effort, FastMode: selection.FastMode, InitialPrompt: question,
		RequestKey: member.DispatchKey, Category: "oracle",
	})
	if err != nil {
		return earlier, err
	}
	reservation.Commit(relation.ChildSessionID)
	_, err = apiBlocking(ctx, "bind new oracle pool member", func() (struct{}, error) {
		return struct{}{}, store.BindOraclePoolMember(member.DispatchKey, relation.ChildSessionID)
	})
	return earlier, err
}

// recoverOraclePoolRounds acts only on the rounds captured at daemon startup.
func recoverOraclePoolRounds(ctx context.Context, rounds []store.OraclePoolRound) error {
	for _, round := range rounds {
		children, err := apiBlocking(ctx, "list pooled oracles for recovery", func() ([]store.OraclePoolChild, error) { return store.OraclePoolChildren(round.OwnerSessionID) })
		if err != nil {
			return err
		}
		for _, member := range round.Members {
			if member.OutcomeJSON != nil {
				continue
			}
			childID := member.ChildSessionID
			registered := false
			for _, child := range children {
				if child.Relation.RequestKey == member.DispatchKey {
					id := child.Relation.ChildSessionID
					childID, registered = &id, true
					if _, err := apiBlocking(ctx, "bind recovered oracle pool member", func() (struct{}, error) { return struct{}{}, store.BindOraclePoolMember(member.DispatchKey, id) }); err != nil {
						var settled store.OraclePoolMemberSettled
						if errors.As(err, &settled) {
							childID = nil
							break
						}
						return err
					}
					break
				}
			}
			if childID == nil {
				if _, err := apiBlocking(ctx, "settle unsent oracle pool question", func() (struct{}, error) {
					return struct{}{}, store.SettleOraclePoolMember(member.DispatchKey, core.OraclePoolOutcome{State: "failed", Failure: "Mjolnir restarted before the question was sent"})
				}); err != nil {
					return err
				}
				continue
			}
			record, err := apiBlocking(ctx, "read recovered oracle", func() (*core.SessionRecord, error) { return store.ReadDurableSessionRecord(*childID) })
			if err != nil {
				return err
			}
			if record == nil {
				if _, err := apiBlocking(ctx, "settle missing oracle pool child", func() (struct{}, error) {
					return struct{}{}, store.SettleOraclePoolMember(member.DispatchKey, core.OraclePoolOutcome{State: "failed", Failure: "the oracle stopped"})
				}); err != nil {
					return err
				}
				continue
			}
			if record.State == core.SessionStateLost || record.State == core.SessionStateError || record.State == core.SessionStateDestroyedWithDataLoss {
				if _, err := apiBlocking(ctx, "settle stopped oracle pool child", func() (struct{}, error) { return struct{}{}, store.SettleOraclePoolLoss(*childID) }); err != nil {
					return err
				}
				continue
			}
			if !registered {
				mailbox, _, accepted, err := parentInputAcceptance(ctx, *childID, member.DispatchKey)
				if err != nil {
					return err
				}
				if !mailbox && !accepted {
					if _, err := apiBlocking(ctx, "settle unsent oracle pool question", func() (struct{}, error) {
						return struct{}{}, store.SettleOraclePoolMember(member.DispatchKey, core.OraclePoolOutcome{State: "failed", Failure: "Mjolnir restarted before the question was sent"})
					}); err != nil {
						return err
					}
				}
			}
		}
	}
	return nil
}
