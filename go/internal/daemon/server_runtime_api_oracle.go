// Port of mj-daemon/src/server_runtime/api/oracle.rs.

// `ask_oracle`: a primary's one read-only advisor. The first question starts
// the oracle the way `spawn` starts a child, and later questions reach it the
// way a parent's `send_message` reaches a child.

package daemon

import (
	"context"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/BrokkAi/acp-go/jsonvalue"
	"github.com/BrokkAi/mjolnir/go/internal/accounts"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/server"
	"github.com/BrokkAi/mjolnir/go/internal/sessiontypes"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/wiretypes"
)

const acceptedNextAction = "The oracle's answer arrives later as a Mjolnir message. Do independent work meanwhile; if none remains, end your turn with a brief waiting status."

// oraclePoolError keeps infrastructure failures queued, while an open-round
// refusal remains an ordinary answer to the caller.
func oraclePoolError(err error) error {
	if err == nil {
		return nil
	}
	var open store.OraclePoolRoundOpen
	var settled store.OraclePoolMemberSettled
	var retryable *retryableDelegationError
	if errors.As(err, &open) || errors.As(err, &settled) || errors.As(err, &retryable) {
		return err
	}
	return &retryableDelegationError{err}
}

// oraclePoolStore makes every store failure retryable at the pool boundary.
func oraclePoolStore[T any](ctx context.Context, label string, work func() (T, error)) (T, error) {
	value, err := apiBlocking(ctx, label, work)
	return value, oraclePoolError(err)
}

func (a *ApiBackend) askOracle(ctx context.Context, primaryID string, request *core.SubagentToolRequest, prepared *store.PreparedDelegation, message string) (any, error) {
	if strings.TrimSpace(message) == "" {
		return nil, errors.New("the question cannot be empty")
	}
	ownsEnvironment, err := oraclePoolStore(ctx, "check oracle workspace ownership", func() (bool, error) {
		return store.SessionOwnsEnvironment(primaryID)
	})
	if err != nil {
		return nil, oraclePoolError(err)
	}
	if !ownsEnvironment {
		return nil, errors.New("only workspace owners may ask the oracle")
	}
	question := "Question:\n" + message
	primary, found := a.exports.SessionRecord(primaryID)
	if !found {
		return nil, errors.New("primary session disappeared")
	}
	config := a.exports.SubagentConfig()
	type roundLookup struct{ found bool }
	lookup, err := oraclePoolStore(ctx, "check existing oracle pool round", func() (roundLookup, error) {
		_, found, err := store.LoadOraclePoolRound(primaryID, request.RequestID)
		if err != nil {
			return roundLookup{}, err
		}
		return roundLookup{found}, nil
	})
	if err != nil {
		return nil, oraclePoolError(err)
	}
	if lookup.found || (config.PoolsOracles() && (prepared == nil || prepared.Spawn == nil)) {
		if !lookup.found && len(primary.EffectiveOracle(&config)) == 0 {
			return nil, errors.New("The oracle is not configured for this session.")
		}
		result, err := a.askOraclePool(ctx, primaryID, primary.LastProfile, request, question, slices.Clone(primary.EffectiveOracle(&config)))
		return result, oraclePoolError(err)
	}
	// A replay of a start that already chose its model starts it again
	// unchanged, as `spawn` does.
	var selected store.PreparedSpawn
	// The quota placement the selection reserved. Rust releases it when the
	// slot is dropped; here every path that does not commit it releases it.
	var reservation *server.ReservationSlot
	defer func() {
		if reservation != nil {
			reservation.Release()
		}
	}()
	if prepared != nil && prepared.Spawn != nil {
		selected = *prepared.Spawn
	} else {
		primary, found := a.exports.SessionRecord(primaryID)
		if !found {
			return nil, errors.New("primary session disappeared")
		}
		subagentConfig := a.exports.SubagentConfig()
		choices := slices.Clone(primary.EffectiveOracle(&subagentConfig))
		if len(choices) == 0 {
			return nil, errors.New("The oracle is not configured for this session.")
		}
		oracle, found, err := a.liveOracle(ctx, primaryID)
		if err != nil {
			return nil, err
		}
		var exhausted *exhaustedOraclePlacement
		if found {
			exhausted, err = a.oracleQuotaExhausted(ctx, primaryID, oracle)
			if err != nil {
				return nil, err
			}
			stale := false
			if record, ok := a.exports.SessionRecord(oracle); ok && record.State == core.SessionStateParked {
				digest, err := apiBlocking(ctx, "load oracle instructions digest", func() (string, error) { return store.SubagentOracleInstructionsDigest(oracle) })
				if err != nil {
					return nil, err
				}
				stale = digest != core.OracleInstructionsDigest()
			}
			if exhausted == nil && !stale {
				return a.askLiveOracle(ctx, oracle, question, request)
			}
			mailbox, _, accepted, err := parentInputAcceptance(ctx, oracle, request.RequestID)
			if err != nil {
				return nil, err
			}
			if mailbox || accepted {
				return a.askLiveOracle(ctx, oracle, question, request)
			}
		}
		selection, err := server.ResolveOracleSelection(ctx, a.asSubagentBackend(), primary.LastProfile, choices)
		if err != nil {
			if found {
				return a.askLiveOracle(ctx, oracle, question, request)
			}
			return nil, errors.New(apiFailureText(err))
		}
		// A choice that pins a profile skips the health filter, so selection
		// can return the exhausted pair itself; a fresh oracle there would
		// fail the same way and lose the existing context.
		if exhausted != nil && selection.ProfileID == exhausted.profileID && selection.Model == exhausted.model {
			selection.Reservation.Release()
			return a.askLiveOracle(ctx, oracle, question, request)
		}
		held := selection.Reservation
		reservation = &held
		selected = store.PreparedSpawn{
			Harness:   &selection.SelectedHarness,
			ProfileID: selection.ProfileID,
			Model:     selection.Model,
			Effort:    selection.Effort,
			FastMode:  selection.FastMode,
			Prompt:    question,
		}
		if found {
			selected.ReplacesOracle = oracle
		}
		if prepared != nil {
			requestID := request.RequestID
			selected, err = apiBlocking(ctx, "persist selected oracle", func() (store.PreparedSpawn, error) {
				return store.PrepareDelegationSpawn(primaryID, requestID, selected)
			})
			if err != nil {
				return nil, err
			}
		}
	}
	model := selected.Model
	relation, err := a.StartSubagent(ctx, sessiontypes.RegisterSubagentRequest{
		SpawnWorktree:       nil,
		NoGithubCredentials: false,
		Kind:                core.SubagentKindOracle,
		ReplacesOracle:      selected.ReplacesOracle,
		Orchestrator:        false,
		ReviewerLaunch:      nil,
		ParentSessionID:     primaryID,
		TaskName:            "oracle",
		ExpectedHarness:     selected.Harness,
		ProfileID:           selected.ProfileID,
		Model:               &model,
		Effort:              selected.Effort,
		FastMode:            selected.FastMode,
		WorkingDirectory:    "",
		InitialPrompt:       selected.Prompt,
		RequestKey:          request.RequestID,
		ReportRoot:          nil,
		Category:            "oracle",
	})
	var alreadyLive store.OracleAlreadyLive
	switch {
	case err == nil:
		if reservation != nil {
			reservation.Commit(relation.ChildSessionID)
		}
	// A concurrent first question registered the oracle first; this
	// one is an ordinary question to it.
	case errors.As(err, &alreadyLive):
		if reservation != nil {
			reservation.Release()
			reservation = nil
		}
		oracle, found, err := a.liveOracle(ctx, primaryID)
		if err != nil {
			return nil, err
		}
		if !found {
			return nil, errors.New("the oracle stopped before it could be asked")
		}
		return a.askLiveOracle(ctx, oracle, question, request)
	default:
		return nil, err
	}
	// An earlier oracle that cannot answer any more took its context with it.
	listed, err := apiBlocking(ctx, "list earlier oracles", func() ([]core.SubagentRecord, error) {
		return store.ListSubagents(primaryID)
	})
	if err != nil {
		return nil, err
	}
	earlier := slices.ContainsFunc(listed, func(child core.SubagentRecord) bool {
		return child.Kind == core.SubagentKindOracle && child.RequestKey != request.RequestID
	})
	reply := jsonvalue.Object{
		{Key: "status", Value: "accepted"},
		{Key: "next_action", Value: acceptedNextAction},
	}
	if earlier {
		reply.Set("context_lost", true)
		reply.Set("notice", "The earlier oracle could no longer answer, so its context was lost; a fresh oracle is answering.")
	}
	return reply, nil
}

// oracleQuotaExhausted is the oracle's profile and model when shared profile
// health marks that pair out of quota, read from the same health owner and
// effective model that selection and agent listings use.
func (a *ApiBackend) oracleQuotaExhausted(ctx context.Context, parent, oracle string) (*exhaustedOraclePlacement, error) {
	session, found := a.exports.SessionRecord(oracle)
	if !found {
		return nil, nil
	}
	details, err := apiBlocking(ctx, "load oracle selection", func() ([]store.SubagentListingDetails, error) {
		return store.ListSubagentDetailsAmong(parent, []string{oracle})
	})
	if err != nil {
		return nil, err
	}
	index := slices.IndexFunc(details, func(detail store.SubagentListingDetails) bool { return detail.Relation.ChildSessionID == oracle })
	if index < 0 {
		return nil, nil
	}
	projection, available, err := a.exports.RuntimeProjection()
	if err != nil {
		return nil, err
	}
	var current *wiretypes.RuntimeProjection
	if available {
		current = &projection
	}
	model := liveAgentSelection(current, &details[index], &session.LastProfile).Model
	if model == nil {
		return nil, nil
	}
	health := accounts.ProfileHealthShared()
	health.Lock()
	defer health.Unlock()
	mark := health.Health.Unhealthy(session.LastProfile, *model, time.Now())
	// Unmarked quota stops and expired backoffs reuse the oracle. A lost
	// acknowledgement racing replacement can leave both answering.
	if mark == nil || mark.Fault != accounts.ProfileFaultQuotaExhausted {
		return nil, nil
	}
	return &exhaustedOraclePlacement{profileID: session.LastProfile, model: *model}, nil
}

type exhaustedOraclePlacement struct{ profileID, model string }

// The primary's newest oracle that can still be asked a question.
func (a *ApiBackend) liveOracle(ctx context.Context, primaryID string) (string, bool, error) {
	oracles, err := apiBlocking(ctx, "list oracles", func() ([]core.SubagentRecord, error) {
		return store.ListSubagents(primaryID)
	})
	if err != nil {
		return "", false, err
	}
	poolChildren, err := apiBlocking(ctx, "list pooled oracles", func() ([]store.OraclePoolChild, error) { return store.OraclePoolChildren(primaryID) })
	if err != nil {
		return "", false, err
	}
	poolKeys := make(map[string]struct{}, len(poolChildren))
	for _, child := range poolChildren {
		poolKeys[child.Relation.RequestKey] = struct{}{}
	}
	for index := len(oracles) - 1; index >= 0; index-- {
		child := oracles[index]
		if _, pooled := poolKeys[child.RequestKey]; pooled {
			continue
		}
		if child.Kind != core.SubagentKindOracle {
			continue
		}
		if record, found := a.exports.SessionRecord(child.ChildSessionID); found && record.State.CanReceiveChildWork() {
			return child.ChildSessionID, true, nil
		}
	}
	return "", false, nil
}

func (a *ApiBackend) askLiveOracle(ctx context.Context, oracleID string, question string, request *core.SubagentToolRequest) (any, error) {
	if _, err := a.deliverToOwnChild(ctx, oracleID, question, request.RequestID, request.CreatedAtMs, core.PeerEvidenceFromMailbox(false)); err != nil {
		return nil, err
	}
	return jsonvalue.Object{
		{Key: "status", Value: "accepted"},
		{Key: "next_action", Value: acceptedNextAction},
	}, nil
}
