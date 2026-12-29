package store

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"os"
	"strings"
	"sync/atomic"
)

// decisionCardsWriteRevision moves every time a decision write commits, so a
// reader that holds the open cards can tell whether they may have changed
// without reading them again.
var decisionCardsWriteRevision atomic.Uint64

// DecisionCardsRevision is the number of decision writes committed by this
// process.
func DecisionCardsRevision() uint64 { return decisionCardsWriteRevision.Load() }

type ProposeDecisionInput struct {
	SessionID, RequestID string
	Proposal             core.DecisionProposalInput
}
type AppendDecisionContextInput struct {
	SessionID, DecisionID, RequestID string
	Append                           core.DecisionAppendInput
}
type RespondDecisionInput struct {
	SessionID, DecisionID string
	Kind                  core.DecisionResponseKind
	OptionID, Note        string
}
type ProposeDecisionOutcome struct {
	Card         core.DecisionCard
	OperatorAway bool
	// NewArtifacts are the image copies this call asked for. A retry of a
	// card already stored asks for none.
	NewArtifacts []DecisionArtifactJob
}

// AppendDecisionContextOutcome is the card after an append, and the image
// copies this call asked for.
type AppendDecisionContextOutcome struct {
	Card         core.DecisionCard
	NewArtifacts []DecisionArtifactJob
}
type WithdrawDecisionOutcome struct {
	Status string
	Card   core.DecisionCard
}
type RespondDecisionOutcome struct {
	Card      core.DecisionCard
	Duplicate bool
}
type VisibleDecisionCard struct {
	Card core.DecisionCard
}
type DecisionAlreadyResolvedError struct{ Card core.DecisionCard }

func (e DecisionAlreadyResolvedError) Error() string { return "decision already resolved" }

type DecisionConflictError struct{ Card core.DecisionCard }

func (e DecisionConflictError) Error() string { return "decision response conflicts with resolution" }

func readDecision(q Queryer, session, id string) (core.DecisionCard, error) {
	var c core.DecisionCard
	var opts, ev, qa string
	err := q.QueryRow(`SELECT decision_id,session_id,status,created_at_ms,resolved_at_ms,response_kind,chosen_option_id,response_note,headline,recommendation,summary,options_json,evidence_json,context_qa_json,kind,COALESCE(review_root,''),COALESCE(review_round,0),COALESCE(review_id,'') FROM decision_cards WHERE session_id=?1 AND decision_id=?2`, session, id).Scan(&c.DecisionID, &c.SessionID, &c.Status, &c.CreatedAtMs, &c.ResolvedAtMs, &c.ResponseKind, &c.ChosenOptionID, &c.ResponseNote, &c.Headline, &c.Recommendation, &c.Summary, &opts, &ev, &qa, &c.Kind, &c.ReviewRoot, &c.ReviewRound, &c.ReviewID)
	if err != nil {
		return c, err
	}
	if err = json.Unmarshal([]byte(opts), &c.Options); err != nil {
		return c, err
	}
	if c.Evidence, err = core.DecodeDecisionEvidence([]byte(ev)); err != nil {
		return c, err
	}
	if err = json.Unmarshal([]byte(qa), &c.ContextQA); err != nil {
		return c, err
	}
	c.UpdatedAtMs = c.CreatedAtMs
	if c.Artifacts, err = readDecisionArtifacts(q, id); err != nil {
		return c, err
	}
	rows, err := q.Query(`SELECT created_at_ms,evidence_json,context_qa_json,COALESCE(user_question,'') FROM decision_card_appends WHERE decision_id=?1 ORDER BY append_seq ASC`, id)
	if err != nil {
		return c, err
	}
	defer rows.Close()
	for rows.Next() {
		var ms int64
		var question string
		if err = rows.Scan(&ms, &ev, &qa, &question); err != nil {
			return c, err
		}
		if question != "" {
			c.UserQuestions = append(c.UserQuestions, core.DecisionUserQuestion{Question: question, AskedAtMs: ms})
		}
		var blocks []core.DecisionEvidenceBlock
		blocks, err = core.DecodeDecisionEvidence([]byte(ev))
		if err != nil {
			return c, err
		}
		var questions []core.DecisionQA
		if err = json.Unmarshal([]byte(qa), &questions); err != nil {
			return c, err
		}
		c.Evidence = append(c.Evidence, blocks...)
		c.ContextQA = append(c.ContextQA, questions...)
		c.UpdatedAtMs = max(c.UpdatedAtMs, ms)
	}
	return c, rows.Err()
}
func encode(v any) (string, error) {
	b, e := json.Marshal(v)
	if string(b) == "null" {
		return "[]", e
	}
	return string(b), e
}
func decisionTx[T any](conn *Connection, f func(*Transaction) (T, error)) (T, error) {
	var zero T
	tx, err := conn.BeginWith(TransactionImmediate)
	if err != nil {
		return zero, err
	}
	defer tx.Rollback()
	v, err := f(tx)
	if err != nil {
		return zero, err
	}
	if err = tx.Commit(); err != nil {
		return zero, err
	}
	decisionCardsWriteRevision.Add(1)
	return v, nil
}
func ProposeDecision(in ProposeDecisionInput) (ProposeDecisionOutcome, error) {
	return submitDatabaseWrite("propose decision", func(c *Connection) (ProposeDecisionOutcome, error) { return proposeDecisionWith(c, in) })
}
func proposeDecisionWith(conn *Connection, in ProposeDecisionInput) (ProposeDecisionOutcome, error) {
	return proposeDecisionWithGate(conn, in, "", 0, nil, false)
}

// ProposeReviewCheckinDecision atomically creates a check-in card and saves its gate.
func ProposeReviewCheckinDecision(in ProposeDecisionInput, root string, round uint32, state *core.TurnReviewState) (ProposeDecisionOutcome, error) {
	return submitDatabaseWrite("propose review check-in", func(conn *Connection) (ProposeDecisionOutcome, error) {
		return proposeDecisionWithGate(conn, in, root, round, state, true)
	})
}

func proposeDecisionWithGate(conn *Connection, in ProposeDecisionInput, root string, round uint32, state *core.TurnReviewState, checkin bool) (ProposeDecisionOutcome, error) {
	return decisionTx(conn, func(tx *Transaction) (ProposeDecisionOutcome, error) {
		var out ProposeDecisionOutcome
		if strings.TrimSpace(in.RequestID) == "" {
			return out, fmt.Errorf("request id required")
		}
		var revision int64
		err := tx.QueryRow("SELECT away,revision FROM operator_away WHERE singleton=1").Scan(&out.OperatorAway, &revision)
		if err != nil && err != sql.ErrNoRows {
			return out, err
		}
		var proposedAwayPeriod *int64
		if out.OperatorAway {
			proposedAwayPeriod = &revision
		}
		id := "dec_" + in.RequestID
		var owner string
		err = tx.QueryRow("SELECT session_id FROM decision_cards WHERE decision_id=?1", id).Scan(&owner)
		if err == nil {
			if owner != in.SessionID {
				return out, fmt.Errorf("decision belongs to another session")
			}
			out.Card, err = readDecision(tx, in.SessionID, id)
			if err != nil {
				return out, err
			}
		} else if err == sql.ErrNoRows {
			var exists, child bool
			if err = tx.QueryRow("SELECT EXISTS(SELECT 1 FROM sessions WHERE session_id=?1), EXISTS(SELECT 1 FROM subagent_sessions WHERE child_session_id=?1)", in.SessionID).Scan(&exists, &child); err != nil {
				return out, err
			}
			if !exists || child {
				return out, fmt.Errorf("decision requires an existing top-level session")
			}
			var archived bool
			var sessionState string
			if err = tx.QueryRow("SELECT archived,state FROM sessions WHERE session_id=?", in.SessionID).Scan(&archived, &sessionState); err != nil {
				return out, err
			}
			if archived {
				return out, fmt.Errorf("decision requires an unarchived session")
			}
			if sessionState == "stopped" {
				moving, err := moveActiveForProposalWith(tx, in.SessionID)
				if err != nil {
					return out, err
				}
				if !moving {
					return out, fmt.Errorf("decision requires an active session")
				}
			}
			if err = core.ValidateDecisionProposal(in.Proposal); err != nil {
				return out, err
			}
			now := core.EpochMillis()
			p := in.Proposal
			p.ContextQA, err = core.AssignDecisionQAIDs(nil, p.ContextQA)
			if err != nil {
				return out, err
			}
			var sources []core.DecisionArtifactSource
			p.Evidence, sources = core.AssignDecisionArtifactIDs(id, 0, p.Evidence)
			out.Card = core.DecisionCard{DecisionID: id, SessionID: in.SessionID, Status: core.DecisionCardStatusOpen, CreatedAtMs: now, UpdatedAtMs: now, Headline: p.Headline, Recommendation: p.Recommendation, Summary: p.Summary, Options: p.Options, Evidence: p.Evidence, ContextQA: p.ContextQA}
			if checkin {
				out.Card.Kind = core.DecisionCardKindReviewCheckin
				out.Card.ReviewRoot = root
				out.Card.ReviewRound = round
				if state != nil {
					if id := state.ReviewChains[root].LastCountedReviewID; id != nil {
						out.Card.ReviewID = *id
					}
				}
			}
			opts, err := encode(p.Options)
			if err != nil {
				return out, err
			}
			ev, err := encode(p.Evidence)
			if err != nil {
				return out, err
			}
			qa, err := encode(p.ContextQA)
			if err != nil {
				return out, err
			}
			if err = core.ValidateDecisionDelivery(out.Card); err != nil {
				return out, err
			}
			if checkin {
				if _, err = withdrawReviewCheckinCardsWith(tx, in.SessionID, []string{root}); err != nil {
					return out, err
				}
			}
			seq, err := nextDecisionChangeSeq(tx)
			if err != nil {
				return out, err
			}
			var reviewRoot, reviewRound any
			if checkin {
				reviewRoot, reviewRound = root, round
			}
			_, err = tx.Exec(`INSERT INTO decision_cards(decision_id,session_id,status,created_at_ms,change_seq,created_seq,headline,recommendation,summary,options_json,evidence_json,context_qa_json,proposed_away_period,kind,review_root,review_round,review_id) VALUES (?1,?2,'open',?3,?11,?11,?4,?5,?6,?7,?8,?9,?10,?14,?12,?13,NULLIF(?15,''))`, id, in.SessionID, now, p.Headline, p.Recommendation, p.Summary, opts, ev, qa, proposedAwayPeriod, seq, reviewRoot, reviewRound, out.Card.Kind, out.Card.ReviewID)
			if err != nil {
				return out, err
			}
			if out.NewArtifacts, err = insertDecisionArtifacts(tx, in.SessionID, id, sources, now); err != nil {
				return out, err
			}
			if out.Card.Artifacts, err = readDecisionArtifacts(tx, id); err != nil {
				return out, err
			}
			if state != nil {
				if err = saveTurnReviewStateWith(tx, in.SessionID, state); err != nil {
					return out, err
				}
			}
		} else {
			return out, err
		}
		return out, nil
	})
}

type AskDecisionQuestionInput struct{ SessionID, DecisionID, RequestID, Question string }
type AskDecisionQuestionOutcome = RespondDecisionOutcome

func AskDecisionQuestion(in AskDecisionQuestionInput) (AskDecisionQuestionOutcome, error) {
	out, err := submitDatabaseWrite("ask decision question", func(conn *Connection) (AskDecisionQuestionOutcome, error) {
		return askDecisionQuestionWith(conn, in)
	})
	if err == nil && !out.Duplicate {
		NotifyMailboxTargetChanged(in.SessionID)
	}
	return out, err
}

func askDecisionQuestionWith(conn *Connection, in AskDecisionQuestionInput) (AskDecisionQuestionOutcome, error) {
	return decisionTx(conn, func(tx *Transaction) (AskDecisionQuestionOutcome, error) {
		var out AskDecisionQuestionOutcome
		id, question := strings.TrimSpace(in.RequestID), strings.TrimSpace(in.Question)
		if id == "" || question == "" {
			return out, core.InvalidDecisionResponse("request id and question required")
		}
		c, err := readDecision(tx, in.SessionID, in.DecisionID)
		if err != nil {
			return out, err
		}
		id = "ask:" + id
		var previous string
		err = tx.QueryRow(`SELECT COALESCE(user_question,'') FROM decision_card_appends WHERE decision_id=? AND request_id=?`, c.DecisionID, id).Scan(&previous)
		if err == nil {
			if previous != question {
				return out, DecisionConflictError{c}
			}
			return AskDecisionQuestionOutcome{Card: c, Duplicate: true}, nil
		}
		if err != sql.ErrNoRows {
			return out, err
		}
		if c.Status != core.DecisionCardStatusOpen {
			return out, DecisionConflictError{c}
		}
		if err := checkDecisionRecipient(tx, c); err != nil {
			return out, err
		}
		seq, err := nextDecisionAppendSeq(tx, c.DecisionID)
		if err != nil {
			return out, err
		}
		now := core.EpochMillis()
		event, err := core.ValidateDecisionQuestion(c, question, seq, now)
		if err != nil {
			return out, err
		}
		encoded, err := core.SerdeJSON(event)
		if err != nil {
			return out, err
		}
		c.UserQuestions = append(c.UserQuestions, core.DecisionUserQuestion{Question: question, AskedAtMs: now})
		c.UpdatedAtMs = max(c.UpdatedAtMs, now)
		result, err := tx.Exec(`INSERT INTO decision_card_appends(decision_id,request_id,session_id,created_at_ms,append_seq,evidence_json,context_qa_json,user_question)
 VALUES(?,?,?,?,?,'[]','[]',?)`, c.DecisionID, id, c.SessionID, now, seq, question)
		if err != nil {
			return out, err
		}
		if n, err := result.RowsAffected(); err != nil {
			return out, err
		} else if n != 1 {
			return out, fmt.Errorf("decision question was not saved")
		}
		if err := stampDecisionChange(tx, c.DecisionID); err != nil {
			return out, err
		}
		queued, err := EnqueueTurnMailboxEventWith(tx, event.Key, c.SessionID, string(encoded), true)
		if err != nil {
			return out, err
		}
		if failed, ok := queued.(EnqueuedFailed); ok {
			return out, core.RefusalPrecondition(failed.Value)
		}
		if !queued.Inserted() {
			return out, core.RefusalPreconditionf("decision question could not be queued")
		}
		return AskDecisionQuestionOutcome{Card: c}, nil
	})
}

func nextDecisionAppendSeq(tx *Transaction, id string) (int64, error) {
	var seq int64
	err := tx.QueryRow("SELECT COALESCE(MAX(append_seq), 0) + 1 FROM decision_card_appends WHERE decision_id=?1", id).Scan(&seq)
	return seq, err
}

func AppendDecisionContext(in AppendDecisionContextInput) (AppendDecisionContextOutcome, error) {
	return submitDatabaseWrite("append decision context", func(c *Connection) (AppendDecisionContextOutcome, error) {
		return appendDecisionContextWith(c, in)
	})
}
func appendDecisionContextWith(conn *Connection, in AppendDecisionContextInput) (AppendDecisionContextOutcome, error) {
	return decisionTx(conn, func(tx *Transaction) (AppendDecisionContextOutcome, error) {
		if strings.TrimSpace(in.RequestID) == "" {
			return AppendDecisionContextOutcome{}, fmt.Errorf("request id required")
		}
		c, err := readDecision(tx, in.SessionID, in.DecisionID)
		if err != nil {
			return AppendDecisionContextOutcome{Card: c}, err
		}
		out := AppendDecisionContextOutcome{Card: c}
		var exists bool
		if err = tx.QueryRow("SELECT EXISTS(SELECT 1 FROM decision_card_appends WHERE decision_id=?1 AND request_id=?2)", in.DecisionID, in.RequestID).Scan(&exists); err != nil || exists {
			return out, err
		}
		if c.Status != core.DecisionCardStatusOpen {
			return out, DecisionAlreadyResolvedError{c}
		}
		if len(in.Append.Evidence) == 0 && len(in.Append.ContextQA) == 0 {
			return out, fmt.Errorf("append context required")
		}
		if err = core.ValidateDecisionContext(in.Append.Evidence, in.Append.ContextQA); err != nil {
			return out, err
		}
		qaAssigned, err := core.AssignDecisionQAIDs(c.ContextQA, in.Append.ContextQA)
		if err != nil {
			return out, err
		}
		nextSeq, err := nextDecisionAppendSeq(tx, c.DecisionID)
		if err != nil {
			return out, err
		}
		now := core.EpochMillis()
		evidence, sources := core.AssignDecisionArtifactIDs(c.DecisionID, len(c.Artifacts), in.Append.Evidence)
		ev, err := encode(evidence)
		if err != nil {
			return out, err
		}
		qa, err := encode(qaAssigned)
		if err != nil {
			return out, err
		}
		inserted, err := tx.Exec(`INSERT INTO decision_card_appends(decision_id,request_id,session_id,created_at_ms,append_seq,evidence_json,context_qa_json) VALUES (?1,?2,?3,?4,?5,?6,?7) ON CONFLICT(decision_id,request_id) DO NOTHING`, in.DecisionID, in.RequestID, in.SessionID, now, nextSeq, ev, qa)
		if err != nil {
			return out, err
		}
		if rows, err := inserted.RowsAffected(); err != nil {
			return out, err
		} else if rows > 0 {
			if out.NewArtifacts, err = insertDecisionArtifacts(tx, in.SessionID, in.DecisionID, sources, now); err != nil {
				return out, err
			}
			if err := stampDecisionChange(tx, in.DecisionID); err != nil {
				return out, err
			}
		}
		out.Card, err = readDecision(tx, in.SessionID, in.DecisionID)
		return out, err
	})
}

func WithdrawDecision(sessionID, decisionID string) (WithdrawDecisionOutcome, error) {
	return submitDatabaseWrite("withdraw decision", func(c *Connection) (WithdrawDecisionOutcome, error) {
		return withdrawDecisionWith(c, sessionID, decisionID)
	})
}
func withdrawDecisionWith(conn *Connection, session, id string) (WithdrawDecisionOutcome, error) {
	return decisionTx(conn, func(tx *Transaction) (WithdrawDecisionOutcome, error) {
		var out WithdrawDecisionOutcome
		c, err := readDecision(tx, session, id)
		if err != nil {
			return out, err
		}
		if c.IsReviewCheckin() {
			return out, fmt.Errorf("review check-in cards must be withdrawn through the review gate")
		}
		if c.Status == core.DecisionCardStatusAnswered {
			return WithdrawDecisionOutcome{Status: "already_answered", Card: c}, nil
		}
		if c.Status == core.DecisionCardStatusOpen {
			now := core.EpochMillis()
			seq, err := nextDecisionChangeSeq(tx)
			if err != nil {
				return out, err
			}
			_, err = tx.Exec("UPDATE decision_cards SET status='withdrawn',resolved_at_ms=?1,change_seq=?3 WHERE decision_id=?2", now, id, seq)
			if err != nil {
				return out, err
			}
			c.Status = core.DecisionCardStatusWithdrawn
			c.ResolvedAtMs = &now
			c.Artifacts = nil // the close deleted them
		}
		return WithdrawDecisionOutcome{Status: "withdrawn", Card: c}, nil
	})
}

// WithdrawReviewCheckinDecision atomically withdraws the card and saves its gate.
func WithdrawReviewCheckinDecision(sessionID, decisionID string, state *core.TurnReviewState) (WithdrawDecisionOutcome, error) {
	return submitDatabaseWrite("withdraw review check-in", func(conn *Connection) (WithdrawDecisionOutcome, error) {
		return withdrawReviewCheckinDecisionWith(conn, sessionID, decisionID, state)
	})
}

func withdrawReviewCheckinDecisionWith(conn *Connection, sessionID, decisionID string, state *core.TurnReviewState) (WithdrawDecisionOutcome, error) {
	return decisionTx(conn, func(tx *Transaction) (WithdrawDecisionOutcome, error) {
		c, err := readDecision(tx, sessionID, decisionID)
		if err != nil {
			return WithdrawDecisionOutcome{}, err
		}
		if !c.IsReviewCheckin() {
			return WithdrawDecisionOutcome{}, fmt.Errorf("decision is not a review check-in")
		}
		if c.Status == core.DecisionCardStatusAnswered {
			return WithdrawDecisionOutcome{Status: "already_answered", Card: c}, nil
		}
		if c.Status == core.DecisionCardStatusOpen {
			now := core.EpochMillis()
			seq, err := nextDecisionChangeSeq(tx)
			if err != nil {
				return WithdrawDecisionOutcome{}, err
			}
			if _, err = tx.Exec("UPDATE decision_cards SET status='withdrawn',resolved_at_ms=?1,change_seq=?2 WHERE decision_id=?3", now, seq, decisionID); err != nil {
				return WithdrawDecisionOutcome{}, err
			}
			if state != nil {
				if err = saveTurnReviewStateWith(tx, sessionID, state); err != nil {
					return WithdrawDecisionOutcome{}, err
				}
			}
			c.Status = core.DecisionCardStatusWithdrawn
			c.ResolvedAtMs = &now
			c.Artifacts = nil // the close deleted them
		}
		return WithdrawDecisionOutcome{Status: "withdrawn", Card: c}, nil
	})
}
func RespondDecision(in RespondDecisionInput) (RespondDecisionOutcome, error) {
	out, err := submitDatabaseWrite("respond decision", func(c *Connection) (RespondDecisionOutcome, error) { return respondDecisionWith(c, in) })
	if err == nil && !out.Duplicate {
		NotifyMailboxTargetChanged(in.SessionID)
	}
	return out, err
}
func respondDecisionWith(conn *Connection, in RespondDecisionInput) (RespondDecisionOutcome, error) {
	return decisionTx(conn, func(tx *Transaction) (RespondDecisionOutcome, error) { return respondDecisionInTx(tx, in) })
}

func checkDecisionRecipient(tx *Transaction, c core.DecisionCard) error {
	var archived bool
	if err := tx.QueryRow("SELECT archived FROM sessions WHERE session_id=?1", c.SessionID).Scan(&archived); err != nil {
		return err
	}
	if archived {
		return core.RefusalPreconditionf("target session is archived and cannot receive messages")
	}
	return nil
}

func respondDecisionInTx(tx *Transaction, in RespondDecisionInput) (RespondDecisionOutcome, error) {
	var out RespondDecisionOutcome
	c, err := readDecision(tx, in.SessionID, in.DecisionID)
	if err != nil {
		return out, err
	}
	if c.Status == core.DecisionCardStatusAnswered {
		if c.ResponseKind == in.Kind && c.ChosenOptionID == in.OptionID && c.ResponseNote == in.Note {
			return RespondDecisionOutcome{Card: c, Duplicate: true}, nil
		}
		return out, DecisionConflictError{c}
	}
	if c.Status != core.DecisionCardStatusOpen {
		return out, DecisionConflictError{c}
	}
	if err := checkDecisionRecipient(tx, c); err != nil {
		return out, err
	}
	now := core.EpochMillis()
	event, err := core.ValidateDecisionResponse(c, in.Kind, in.OptionID, in.Note, now)
	if err != nil {
		return out, err
	}
	encoded, err := core.SerdeJSON(event)
	if err != nil {
		return out, err
	}
	seq, err := nextDecisionChangeSeq(tx)
	if err != nil {
		return out, err
	}
	_, err = tx.Exec("UPDATE decision_cards SET status='answered',response_kind=?1,chosen_option_id=?2,response_note=?3,resolved_at_ms=?4,change_seq=?6 WHERE decision_id=?5", in.Kind, in.OptionID, in.Note, now, in.DecisionID, seq)
	if err != nil {
		return out, err
	}
	_, err = EnqueueTurnMailboxEventWith(tx, event.Key, in.SessionID, string(encoded), true)
	if err != nil {
		return out, err
	}
	c.Status = core.DecisionCardStatusAnswered
	c.ResponseKind = in.Kind
	c.ChosenOptionID = in.OptionID
	c.ResponseNote = in.Note
	c.ResolvedAtMs = &now
	c.Artifacts = nil // the close deleted them
	return RespondDecisionOutcome{Card: c}, nil
}

// RespondReviewCheckinDecision atomically commits the answer, mailbox, and review state.
func RespondReviewCheckinDecision(in RespondDecisionInput, state *core.TurnReviewState) (RespondDecisionOutcome, error) {
	out, err := submitDatabaseWrite("respond review check-in", func(conn *Connection) (RespondDecisionOutcome, error) {
		return respondReviewCheckinDecisionWith(conn, in, state)
	})
	if err == nil && !out.Duplicate {
		NotifyMailboxTargetChanged(in.SessionID)
	}
	return out, err
}

func respondReviewCheckinDecisionWith(conn *Connection, in RespondDecisionInput, state *core.TurnReviewState) (RespondDecisionOutcome, error) {
	return decisionTx(conn, func(tx *Transaction) (RespondDecisionOutcome, error) {
		result, err := respondDecisionInTx(tx, in)
		if err != nil {
			return result, err
		}
		if !result.Duplicate && state != nil {
			if err := saveTurnReviewStateWith(tx, in.SessionID, state); err != nil {
				return RespondDecisionOutcome{}, err
			}
		}
		return result, nil
	})
}

// decisionSessionVisibleSQL is the join condition, on a session aliased s,
// under which a session's open cards are shown: core.DecisionSessionVisible.
var decisionSessionVisibleSQL = func() string {
	states := make([]string, 0, len(core.DecisionHiddenSessionStates()))
	for _, state := range core.DecisionHiddenSessionStates() {
		states = append(states, string(state))
	}
	return "s.archived=0 AND s.state NOT IN ('" + strings.Join(states, "','") + "')"
}()

// nextDecisionChangeSeq is the number the card being written takes. It is
// taken inside the write's transaction, so numbers commit in order.
func nextDecisionChangeSeq(tx *Transaction) (int64, error) {
	var seq int64
	if err := tx.QueryRow("UPDATE decision_card_sequence SET seq = seq + 1 WHERE singleton = 1 RETURNING seq").Scan(&seq); err != nil {
		return 0, err
	}
	return seq, nil
}

// stampDecisionChange marks a card as written now.
func stampDecisionChange(tx *Transaction, decisionID string) error {
	seq, err := nextDecisionChangeSeq(tx)
	if err != nil {
		return err
	}
	_, err = tx.Exec("UPDATE decision_cards SET change_seq=?1 WHERE decision_id=?2", seq, decisionID)
	return err
}

// SessionHasOpenDecision reports whether a card of the session waits for its
// answer.
func SessionHasOpenDecision(sessionID string) (bool, error) {
	connection, err := openReader(DatabasePath())
	if err != nil {
		return false, err
	}
	defer connection.Close()
	var open bool
	err = connection.QueryRow("SELECT EXISTS(SELECT 1 FROM decision_cards WHERE session_id=?1 AND status='open')", sessionID).Scan(&open)
	return open, err
}

// LoadOpenDecisionCards reads the open cards of visible sessions.
func LoadOpenDecisionCards() ([]VisibleDecisionCard, error) {
	path := DatabasePath()
	if _, err := os.Stat(path); errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	conn, err := openReader(path)
	if err != nil {
		return nil, err
	}
	defer conn.Close()
	tx, err := conn.BeginWith(TransactionDeferred)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	cards, err := loadOpenDecisionCardsWith(tx)
	if err != nil {
		return nil, err
	}
	if err = tx.Commit(); err != nil {
		return nil, err
	}
	return cards, nil
}

func decisionChangeSeq(q Queryer) (int64, error) {
	var seq int64
	err := q.QueryRow("SELECT seq FROM decision_card_sequence WHERE singleton=1").Scan(&seq)
	return seq, err
}

// LoadRawOpenDecisionCardsSnapshot is every open card, whatever its session,
// with the card change sequence they were read at: one read snapshot of the
// cards alone. The reader decides visibility from its session record, so
// the two are never read at different times.
func LoadRawOpenDecisionCardsSnapshot() ([]core.DecisionCard, int64, error) {
	path := DatabasePath()
	if _, err := os.Stat(path); errors.Is(err, os.ErrNotExist) {
		return nil, 0, nil
	}
	conn, err := openReader(path)
	if err != nil {
		return nil, 0, err
	}
	defer conn.Close()
	tx, err := conn.BeginWith(TransactionDeferred)
	if err != nil {
		return nil, 0, err
	}
	defer tx.Rollback()
	return rawOpenDecisionCardsWith(tx)
}

func rawOpenDecisionCardsWith(q Queryer) ([]core.DecisionCard, int64, error) {
	seq, err := decisionChangeSeq(q)
	if err != nil {
		return nil, 0, err
	}
	type key struct{ session, id string }
	rows, err := q.Query("SELECT session_id,decision_id FROM decision_cards WHERE status='open' ORDER BY created_at_ms DESC,decision_id ASC")
	if err != nil {
		return nil, 0, err
	}
	var keys []key
	for rows.Next() {
		var k key
		if err := rows.Scan(&k.session, &k.id); err != nil {
			rows.Close()
			return nil, 0, err
		}
		keys = append(keys, k)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return nil, 0, err
	}
	cards := make([]core.DecisionCard, 0, len(keys))
	for _, k := range keys {
		card, err := readDecision(q, k.session, k.id)
		if err != nil {
			return nil, 0, err
		}
		cards = append(cards, card)
	}
	return cards, seq, nil
}

// RawDecisionCardChange is one card written since a sequence: open, with its
// body, or no longer open.
type RawDecisionCardChange struct {
	DecisionID string
	SessionID  string
	Open       bool
	Card       *core.DecisionCard
}

// RawDecisionCardDelta is the cards written since a sequence.
type RawDecisionCardDelta struct {
	// Seq is the sequence this delta brings a reader to.
	Seq int64
	// NeedFullReload: the store is not the one the reader's sequence came
	// from (older, or gone), so nothing can be said about what changed.
	NeedFullReload bool
	// Changes is each card written since the sequence, oldest write first.
	Changes []RawDecisionCardChange
}

// LoadRawDecisionCardDelta reads, at one snapshot of the cards alone, the
// cards written after afterSeq.
func LoadRawDecisionCardDelta(afterSeq int64) (RawDecisionCardDelta, error) {
	path := DatabasePath()
	if _, err := os.Stat(path); errors.Is(err, os.ErrNotExist) {
		return RawDecisionCardDelta{NeedFullReload: afterSeq > 0}, nil
	}
	conn, err := openReader(path)
	if err != nil {
		return RawDecisionCardDelta{}, err
	}
	defer conn.Close()
	tx, err := conn.BeginWith(TransactionDeferred)
	if err != nil {
		return RawDecisionCardDelta{}, err
	}
	defer tx.Rollback()
	return rawDecisionCardDeltaWith(tx, afterSeq)
}

func rawDecisionCardDeltaWith(q Queryer, afterSeq int64) (RawDecisionCardDelta, error) {
	seq, err := decisionChangeSeq(q)
	if err != nil {
		return RawDecisionCardDelta{}, err
	}
	if seq < afterSeq {
		return RawDecisionCardDelta{NeedFullReload: true}, nil
	}
	delta := RawDecisionCardDelta{Seq: seq}
	if seq == afterSeq {
		return delta, nil
	}
	rows, err := q.Query("SELECT session_id,decision_id,status FROM decision_cards WHERE change_seq>?1 ORDER BY change_seq ASC", afterSeq)
	if err != nil {
		return RawDecisionCardDelta{}, err
	}
	var written []RawDecisionCardChange
	for rows.Next() {
		var change RawDecisionCardChange
		var status string
		if err := rows.Scan(&change.SessionID, &change.DecisionID, &status); err != nil {
			rows.Close()
			return RawDecisionCardDelta{}, err
		}
		change.Open = status == string(core.DecisionCardStatusOpen)
		written = append(written, change)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return RawDecisionCardDelta{}, err
	}
	for _, change := range written {
		if change.Open {
			card, err := readDecision(q, change.SessionID, change.DecisionID)
			if err != nil {
				return RawDecisionCardDelta{}, err
			}
			change.Card = &card
		}
		delta.Changes = append(delta.Changes, change)
	}
	return delta, nil
}

func loadOpenDecisionCardsWith(conn Queryer) ([]VisibleDecisionCard, error) {
	rows, err := conn.Query(`SELECT d.session_id,d.decision_id FROM decision_cards d JOIN sessions s ON s.session_id=d.session_id WHERE d.status='open' AND ` + decisionSessionVisibleSQL + ` ORDER BY d.created_at_ms DESC,d.decision_id ASC`)
	if err != nil {
		return nil, err
	}
	type row struct{ session, id string }
	var all []row
	for rows.Next() {
		var r row
		if err = rows.Scan(&r.session, &r.id); err != nil {
			rows.Close()
			return nil, err
		}
		all = append(all, r)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return nil, err
	}
	var result []VisibleDecisionCard
	for _, r := range all {
		c, err := readDecision(conn, r.session, r.id)
		if err != nil {
			return nil, err
		}
		result = append(result, VisibleDecisionCard{Card: c})
	}
	return result, nil
}

// LoadDecisionCard reads a card and its appended context in one snapshot.
func LoadDecisionCard(sessionID, decisionID string) (core.DecisionCard, error) {
	conn, err := openReader(DatabasePath())
	if err != nil {
		return core.DecisionCard{}, err
	}
	defer conn.Close()
	tx, err := conn.BeginWith(TransactionDeferred)
	if err != nil {
		return core.DecisionCard{}, err
	}
	defer tx.Rollback()
	c, err := readDecision(tx, sessionID, decisionID)
	if err != nil {
		return c, err
	}
	return c, tx.Commit()
}

func withdrawReviewCheckinCardsWith(tx *Transaction, sessionID string, roots []string) (int, error) {
	count := 0
	for _, root := range roots {
		rows, err := tx.Query("SELECT decision_id FROM decision_cards WHERE session_id=?1 AND review_root=?2 AND kind='review_checkin' AND status='open'", sessionID, root)
		if err != nil {
			return count, err
		}
		var ids []string
		for rows.Next() {
			var id string
			if err = rows.Scan(&id); err != nil {
				rows.Close()
				return count, err
			}
			ids = append(ids, id)
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return count, err
		}
		for _, id := range ids {
			seq, err := nextDecisionChangeSeq(tx)
			if err != nil {
				return count, err
			}
			_, err = tx.Exec("UPDATE decision_cards SET status='withdrawn',resolved_at_ms=?1,change_seq=?2 WHERE decision_id=?3", core.EpochMillis(), seq, id)
			if err != nil {
				return count, err
			}
			count++
		}
	}
	return count, nil
}

// DiscardSessionDecisionsInTx retires the decision inbox at a real stop or archive.
func DiscardSessionDecisionsInTx(tx *Transaction, sessionID string, nowMs int64) (withdrawn int, clearedCheckin bool, err error) {
	return discardSessionDecisionsInTx(tx, sessionID, nowMs, nil)
}

func discardSessionDecisionsInTx(tx *Transaction, sessionID string, nowMs int64, precomputedAnswerOrdinal *uint64) (withdrawn int, clearedCheckin bool, err error) {
	rows, err := tx.Query("SELECT decision_id,kind FROM decision_cards WHERE session_id=? AND status='open' ORDER BY decision_id", sessionID)
	if err != nil {
		return 0, false, err
	}
	type card struct{ id, kind string }
	var cards []card
	for rows.Next() {
		var c card
		if err = rows.Scan(&c.id, &c.kind); err != nil {
			rows.Close()
			return 0, false, err
		}
		cards = append(cards, c)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return 0, false, err
	}
	for _, c := range cards {
		var seq int64
		seq, err = nextDecisionChangeSeq(tx)
		if err != nil {
			return 0, false, err
		}
		_, err = tx.Exec("UPDATE decision_cards SET status='withdrawn',resolved_at_ms=?,change_seq=? WHERE decision_id=?", nowMs, seq, c.id)
		if err != nil {
			return 0, false, err
		}
		withdrawn++
		clearedCheckin = clearedCheckin || c.kind == string(core.DecisionCardKindReviewCheckin)
	}
	if withdrawn > 0 {
		tx.decisionCardsWithdrawn = true
	}
	var discardedOrdinal uint64
	var child bool
	if precomputedAnswerOrdinal != nil {
		err = tx.QueryRow(`SELECT max(decisions_discarded_through_ordinal,
 COALESCE((SELECT applied_event_ordinal FROM materialized_sessions WHERE session_id=?1),0),
 COALESCE((SELECT completed_ordinal FROM session_work_complete WHERE session_id=?1),0),
 ?2),
 EXISTS(SELECT 1 FROM subagent_sessions WHERE child_session_id=?1) FROM sessions WHERE session_id=?1`, sessionID, *precomputedAnswerOrdinal).Scan(&discardedOrdinal, &child)
	} else {
		err = tx.QueryRow(`SELECT max(decisions_discarded_through_ordinal,
 COALESCE((SELECT applied_event_ordinal FROM materialized_sessions WHERE session_id=?1),0),
 COALESCE((SELECT completed_ordinal FROM session_work_complete WHERE session_id=?1),0),
 COALESCE((SELECT max(CAST(json_extract(entry_json,'$.completion.completed_ordinal') AS INTEGER)) FROM activity_feed_entries
 WHERE json_extract(entry_json,'$.session_id')=?1 AND json_extract(entry_json,'$.completion.relevance.answer')=1 AND COALESCE(json_extract(entry_json,'$.answer_dismissed'),0)=0),0)),
 EXISTS(SELECT 1 FROM subagent_sessions WHERE child_session_id=?1) FROM sessions WHERE session_id=?1`, sessionID).Scan(&discardedOrdinal, &child)
	}
	if err != nil {
		return withdrawn, clearedCheckin, err
	}
	if _, err = tx.Exec("UPDATE sessions SET decisions_discarded_through_ordinal=?, decisions_epoch=decisions_epoch+1 WHERE session_id=?", discardedOrdinal, sessionID); err != nil {
		return withdrawn, clearedCheckin, err
	}
	if err = resetWorkCompleteInTx(tx, sessionID, child, discardedOrdinal, nowMs, false); err != nil {
		return withdrawn, clearedCheckin, err
	}
	return withdrawn, clearedCheckin, nil
}

func resetWorkCompleteInTx(tx *Transaction, sessionID string, child bool, baseline uint64, nowMs int64, preserveOpen bool) error {
	var res sql.Result
	var err error
	if child {
		res, err = tx.Exec("DELETE FROM session_work_complete WHERE session_id=?", sessionID)
	} else {
		res, err = tx.Exec(`INSERT INTO session_work_complete(session_id,state,episode_id,reply_id,completed_ordinal,completed_at_ms,idle_since_ms,armed_at_ms,updated_at_ms)
 SELECT ?1,'dismissed','','',?2,0,0,0,?3 WHERE ?2>0 OR EXISTS(SELECT 1 FROM session_work_complete WHERE session_id=?1 AND (?4=0 OR state!='open'))
 ON CONFLICT(session_id) DO UPDATE SET state='dismissed',episode_id='',reply_id='',completed_ordinal=max(session_work_complete.completed_ordinal,excluded.completed_ordinal),idle_since_ms=0,armed_at_ms=0,updated_at_ms=excluded.updated_at_ms
 WHERE (?4=0 OR session_work_complete.state!='open') AND (state!='dismissed' OR episode_id!='' OR reply_id!='' OR completed_ordinal<excluded.completed_ordinal OR idle_since_ms!=0 OR armed_at_ms!=0)`, sessionID, baseline, nowMs, preserveOpen)
	}
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n > 0 {
		tx.decisionCardsWithdrawn = true
		markWorkCompleteChanged(sessionID)
	}
	return nil
}

// PreserveOpenWorkCompleteOnTemporaryStopInTx baselines a temporary stop without losing an open episode.
func PreserveOpenWorkCompleteOnTemporaryStopInTx(tx *Transaction, sessionID string, nowMs int64) error {
	var ordinal uint64
	var child bool
	err := tx.QueryRow(`SELECT max(COALESCE((SELECT applied_event_ordinal FROM materialized_sessions WHERE session_id=?1),0),COALESCE((SELECT completed_ordinal FROM session_work_complete WHERE session_id=?1),0)), EXISTS(SELECT 1 FROM subagent_sessions WHERE child_session_id=?1) FROM sessions WHERE session_id=?1`, sessionID).Scan(&ordinal, &child)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	return resetWorkCompleteInTx(tx, sessionID, child, ordinal, nowMs, true)
}
