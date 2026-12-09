// Port of mj-store/src/database/review_delivery.rs.

package store

import (
	"fmt"
	"maps"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// PartialReviewEvents is the partial-result mailbox events for the reviewers
// of current that settled with findings since previous. Called inside the
// outcome save transaction: durable outcomes own whether a report is new,
// and the outbox commits with them. No delivery flags to recover.
func PartialReviewEvents(owner string, previous *core.ActiveReviewGroup, current *core.ActiveReviewGroup) []core.MailboxEvent {
	snapshot := &current.Driver
	if _, running := snapshot.Phase.(core.TurnReviewPhaseRunning); !running {
		return []core.MailboxEvent{}
	}
	total := len(snapshot.Roles)
	completed := 0
	for _, role := range snapshot.Roles {
		if role.Outcome != nil {
			completed++
		}
	}
	if previous != nil && previous.Driver.ReviewID != snapshot.ReviewID {
		previous = nil
	}
	events := []core.MailboxEvent{}
	for _, role := range snapshot.Roles {
		if previous != nil {
			settledBefore := false
			for _, prior := range previous.Driver.Roles {
				if prior.Role == role.Role && prior.Outcome != nil {
					settledBefore = true
					break
				}
			}
			if settledBefore {
				continue
			}
		}
		findings, ok := role.Outcome.(core.ReviewVerdictFindings)
		if !ok {
			continue
		}
		report := findings.Synthesis
		for _, delta := range snapshot.Deltas {
			head := ""
			if delta.HeadCommit != nil {
				head = *delta.HeadCommit
			}
			var commits string
			if delta.BaseCommit != nil && *delta.BaseCommit != "" {
				commits = fmt.Sprintf("%s..%s", *delta.BaseCommit, head)
			} else {
				commits = fmt.Sprintf("up to %s", head)
			}
			events = append(events, core.MailboxEvent{
				Key:         fmt.Sprintf("push-review-partial:%s:%s:%s:%s", owner, snapshot.ReviewID, role.Role, delta.Root),
				Source:      "review",
				Wake:        true,
				CreatedAtMs: uint64(max(core.EpochMillis(), 0)),
				Body: core.MailboxEventBodyPlainText{
					Text: fmt.Sprintf("Review %d/%d — partial result for commits %s in %s (review %s).\n%s\n%d of %d reviewers are still running. Independent reviewer reports may overlap. Start investigating and fixing findings you agree with now instead of idling until all reviewers finish. Wait for the final result before committing, pushing, calling override_review, or requesting another review.",
						completed, total, commits, delta.Root, snapshot.ReviewID, report, total-completed, total),
				},
			})
		}
	}
	return events
}

// DeliverReviewVerdict commits the verdict, gate cards, and review state together.
type reviewDeliveryResult struct {
	changed bool
	chains  map[string]core.ReviewChainState
}

func DeliverReviewVerdict(sessionID, reviewID string, state *core.TurnReviewState, resolution core.FinishedReviewResolution, events []core.MailboxEvent, clearedRoots []string) (bool, map[string]core.ReviewChainState, error) {
	result, err := submitDatabaseWrite("deliver review verdict", func(conn *Connection) (reviewDeliveryResult, error) {
		return deliverReviewVerdictWith(conn, sessionID, reviewID, state, resolution, events, clearedRoots)
	})
	if err == nil {
		NotifyMailboxOutboxChanged()
		if result.changed {
			decisionCardsWriteRevision.Add(1)
		}
	}
	return result.changed, result.chains, err
}

func deliverReviewVerdictWith(conn *Connection, sessionID, reviewID string, state *core.TurnReviewState, resolution core.FinishedReviewResolution, events []core.MailboxEvent, clearedRoots []string) (reviewDeliveryResult, error) {
	var result reviewDeliveryResult
	tx, err := conn.BeginWith(TransactionImmediate)
	if err != nil {
		return result, err
	}
	defer tx.Rollback()
	subagent, err := loadSubagentWith(tx, sessionID)
	if err != nil {
		return result, err
	}
	updated := *state
	updated.ReviewChains = maps.Clone(state.ReviewChains)
	result.chains = make(map[string]core.ReviewChainState)
	for _, event := range events {
		if body, ok := event.Body.(core.MailboxEventBodyReviewVerdict); ok {
			if findings, ok := body.Verdict.(core.ReviewVerdictFindings); ok && findings.Evidence.Checkin != nil {
				chain, exists := updated.ReviewChains[body.Repository]
				if !exists || findings.Evidence.ChainRound == nil || chain.Round != *findings.Evidence.ChainRound || !chain.IsArmed() {
					findings.Evidence.Checkin = nil
					findings.Evidence.CheckinDecisionIDs = nil
					body.Verdict = findings
					event.Body = body
				} else {
					target := core.ReviewCheckinTargetUser
					findings.Evidence.CheckinDecisionIDs = nil
					if subagent != nil && subagent.HandbackTool {
						target = core.ReviewCheckinTargetParent
					}
					var cardID *string
					if subagent == nil && findings.Evidence.ChainRound != nil {
						card, err := upsertReviewCheckinCardTx(tx, sessionID, reviewID, body.Repository, *findings.Evidence.ChainRound, findings.Synthesis)
						if err != nil {
							return result, err
						}
						cardID = &card.DecisionID
						findings.Evidence.CheckinDecisionIDs = map[string]string{body.Repository: card.DecisionID}
						result.changed = true
					}
					if chain, exists := updated.ReviewChains[body.Repository]; exists && findings.Evidence.ChainRound != nil && chain.Round == *findings.Evidence.ChainRound && chain.IsArmed() {
						chain.CheckinDecisionID = cardID
						chain.CheckinTarget = &target
						updated.ReviewChains[body.Repository] = chain
						result.chains[body.Repository] = chain
					}
					findings.Evidence.Checkin = &target
					body.Verdict = findings
					event.Body = body
				}
			}
		}
		encoded, err := core.SerdeJSON(event)
		if err != nil {
			return result, err
		}
		// An older daemon may have queued this verdict before closing the review.
		// Keep its immutable payload: a delivery may already hold a copy.
		var existing bool
		if err := tx.QueryRow("SELECT EXISTS(SELECT 1 FROM mailbox_outbox WHERE event_key=?1 AND target_session_id=?2)", event.Key, sessionID).Scan(&existing); err != nil {
			return result, err
		}
		if existing {
			continue
		}
		if _, err := EnqueueMailboxEventWith(tx, event.Key, sessionID, string(encoded), event.Wake, subagent != nil); err != nil {
			return result, err
		}
	}
	if _, err := closeTurnReviewStateWith(tx, sessionID, reviewID, &updated, resolution); err != nil {
		return result, err
	}
	if len(clearedRoots) > 0 {
		n, err := withdrawReviewCheckinCardsWith(tx, sessionID, clearedRoots)
		if err != nil {
			return result, err
		}
		result.changed = result.changed || n > 0
	}
	if err := tx.Commit(); err != nil {
		return result, err
	}
	return result, nil
}

func CommitSupervisorCheckin(sessionID string, state *core.TurnReviewState) ([]string, error) {
	roots, err := submitDatabaseWrite("supervisor review check-in", func(conn *Connection) ([]string, error) {
		return commitSupervisorCheckinWith(conn, sessionID, state)
	})
	if err == nil && len(roots) > 0 {
		NotifyMailboxOutboxChanged()
	}
	return roots, err
}

func commitSupervisorCheckinWith(conn *Connection, sessionID string, state *core.TurnReviewState) ([]string, error) {
	tx, err := conn.BeginWith(TransactionImmediate)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	rows, err := tx.Query("SELECT DISTINCT review_root FROM decision_cards WHERE session_id=?1 AND kind='review_checkin' AND status='open' AND review_root IS NOT NULL", sessionID)
	if err != nil {
		return nil, err
	}
	skip := make(map[string]struct{})
	for rows.Next() {
		var root string
		if err = rows.Scan(&root); err != nil {
			rows.Close()
			return nil, err
		}
		skip[root] = struct{}{}
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return nil, err
	}
	updated := *state
	updated.ReviewChains = maps.Clone(state.ReviewChains)
	cleared := updated.RecordSupervisorCheckinExcept(skip)
	if len(cleared) == 0 {
		return nil, nil
	}
	if _, err := saveTurnReviewStateTransaction(tx, sessionID, &updated, nil, nil); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return cleared, nil
}

func SaveTurnReviewStateAndWithdrawCards(sessionID string, state *core.TurnReviewState, roots []string) (int, error) {
	count, err := submitDatabaseWrite("save review state and withdraw cards", func(conn *Connection) (int, error) {
		return saveTurnReviewStateAndWithdrawCardsWith(conn, sessionID, state, roots)
	})
	if err == nil {
		NotifyMailboxOutboxChanged()
		if count > 0 {
			decisionCardsWriteRevision.Add(1)
		}
	}
	return count, err
}

func saveTurnReviewStateAndWithdrawCardsWith(conn *Connection, sessionID string, state *core.TurnReviewState, roots []string) (int, error) {
	tx, err := conn.BeginWith(TransactionImmediate)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	if _, err := saveTurnReviewStateTransaction(tx, sessionID, state, nil, nil); err != nil {
		return 0, err
	}
	n, err := withdrawReviewCheckinCardsWith(tx, sessionID, roots)
	if err != nil {
		return 0, err
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	return n, nil
}
