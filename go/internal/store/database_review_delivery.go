// Port of mj-store/src/database/review_delivery.rs.

package store

import (
	"encoding/json"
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

func DeliverReviewVerdict(sessionID, reviewID string, state *core.TurnReviewState, resolution core.FinishedReviewResolution, events []core.MailboxEvent, supportsCheckinCard bool, runs []core.ReviewRunRecord) (bool, map[string]core.ReviewChainState, error) {
	result, err := submitDatabaseWrite("deliver review verdict", func(conn *Connection) (reviewDeliveryResult, error) {
		return deliverReviewVerdictWith(conn, sessionID, reviewID, state, resolution, events, supportsCheckinCard, runs)
	})
	if err == nil {
		NotifyMailboxTargetChanged(sessionID)
		if result.changed {
			decisionCardsWriteRevision.Add(1)
		}
	}
	return result.changed, result.chains, err
}

func deliverReviewVerdictWith(conn *Connection, sessionID, reviewID string, state *core.TurnReviewState, resolution core.FinishedReviewResolution, events []core.MailboxEvent, supportsCheckinCard bool, runs []core.ReviewRunRecord) (reviewDeliveryResult, error) {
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
		var existing bool
		if err := tx.QueryRow("SELECT EXISTS(SELECT 1 FROM mailbox_outbox WHERE event_key=?1 AND target_session_id=?2)", event.Key, sessionID).Scan(&existing); err != nil {
			return result, err
		}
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
					if subagent == nil && supportsCheckinCard {
						target = core.ReviewCheckinTargetCard
					} else if subagent != nil && subagent.HandbackTool {
						target = core.ReviewCheckinTargetParent
					}
					var cardID *string
					if existing {
						// A previously queued verdict is immutable. Keep its gate consistent
						// with the instructions the worker may already have received.
						var encoded string
						if err := tx.QueryRow("SELECT event_json FROM mailbox_outbox WHERE event_key=?1 AND target_session_id=?2", event.Key, sessionID).Scan(&encoded); err != nil {
							return result, err
						}
						var prior core.MailboxEvent
						if err := json.Unmarshal([]byte(encoded), &prior); err != nil {
							return result, fmt.Errorf("decode existing review verdict: %w", err)
						}
						if priorBody, ok := prior.Body.(core.MailboxEventBodyReviewVerdict); ok {
							if priorFindings, ok := priorBody.Verdict.(core.ReviewVerdictFindings); ok && priorFindings.Evidence.Checkin != nil {
								target = *priorFindings.Evidence.Checkin
								if id := priorFindings.Evidence.CheckinDecisionIDs[body.Repository]; id != "" {
									cardID = &id
								}
							}
						}
					}
					if existing && chain.CheckinTarget != nil {
						target = *chain.CheckinTarget
						cardID = chain.CheckinDecisionID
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
		// Previously queued verdicts are immutable, and retain their chat gate.
		if existing {
			continue
		}
		if _, err := EnqueueMailboxEventWith(tx, event.Key, sessionID, string(encoded), event.Wake, subagent != nil || event.Wake); err != nil {
			return result, err
		}
	}
	finished := core.EpochMillis()
	for _, run := range runs {
		chain := updated.ReviewChains[run.Root]
		armed := chain.IsArmed() || result.chains[run.Root].CheckinTarget != nil
		if _, err := tx.Exec(`INSERT INTO review_runs(parent_session_id,review_id,root,chain_round,base_commit,head_commit,
 previous_head,current_tree,stacked,changed_files,changed_lines,verdict,complete,checkin_armed,finished_at_ms)
 VALUES (?,?,?,?,?,?,NULLIF(?,''),NULLIF(?,''),NULLIF(?,''),?,?,?,?,?,?)
 ON CONFLICT(parent_session_id,review_id,root) DO NOTHING`, sessionID, reviewID, run.Root, run.ChainRound,
			run.BaseCommit, run.HeadCommit, run.PreviousHead, run.CurrentTree, run.Stacked, run.ChangedFiles, run.ChangedLines,
			run.Verdict, run.Complete, armed, finished); err != nil {
			return result, err
		}
	}
	if _, err := closeTurnReviewStateWith(tx, sessionID, reviewID, &updated, resolution); err != nil {
		return result, err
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
		NotifyMailboxTargetChanged(sessionID)
	}
	return roots, err
}

func commitSupervisorCheckinWith(conn *Connection, sessionID string, state *core.TurnReviewState) ([]string, error) {
	tx, err := conn.BeginWith(TransactionImmediate)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	updated := *state
	updated.ReviewChains = maps.Clone(state.ReviewChains)
	cleared := updated.RecordSupervisorCheckinRoots()
	if len(cleared) == 0 {
		return nil, nil
	}
	if _, err := saveTurnReviewStateTransaction(tx, sessionID, &updated, nil, nil, nil); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return cleared, nil
}
