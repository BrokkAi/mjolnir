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
	Card      core.DecisionCard
	Suspended bool
}
type DecisionAlreadyResolvedError struct{ Card core.DecisionCard }

func (e DecisionAlreadyResolvedError) Error() string { return "decision already resolved" }

type DecisionConflictError struct{ Card core.DecisionCard }

func (e DecisionConflictError) Error() string { return "decision response conflicts with resolution" }

func readDecision(q Queryer, session, id string) (core.DecisionCard, error) {
	var c core.DecisionCard
	var opts, ev, qa string
	err := q.QueryRow(`SELECT decision_id,session_id,status,created_at_ms,resolved_at_ms,response_kind,chosen_option_id,response_note,headline,recommendation,summary,options_json,evidence_json,context_qa_json FROM decision_cards WHERE session_id=?1 AND decision_id=?2`, session, id).Scan(&c.DecisionID, &c.SessionID, &c.Status, &c.CreatedAtMs, &c.ResolvedAtMs, &c.ResponseKind, &c.ChosenOptionID, &c.ResponseNote, &c.Headline, &c.Recommendation, &c.Summary, &opts, &ev, &qa)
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
	rows, err := q.Query(`SELECT created_at_ms,evidence_json,context_qa_json FROM decision_card_appends WHERE decision_id=?1 ORDER BY append_seq ASC`, id)
	if err != nil {
		return c, err
	}
	defer rows.Close()
	for rows.Next() {
		var ms int64
		if err = rows.Scan(&ms, &ev, &qa); err != nil {
			return c, err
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
			if err = core.ValidateDecisionProposal(in.Proposal); err != nil {
				return out, err
			}
			now := core.EpochMillis()
			p := in.Proposal
			p.ContextQA, err = core.AssignDecisionQAIDs(nil, p.ContextQA)
			if err != nil {
				return out, err
			}
			out.Card = core.DecisionCard{DecisionID: id, SessionID: in.SessionID, Status: core.DecisionCardStatusOpen, CreatedAtMs: now, UpdatedAtMs: now, Headline: p.Headline, Recommendation: p.Recommendation, Summary: p.Summary, Options: p.Options, Evidence: p.Evidence, ContextQA: p.ContextQA}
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
			if err = core.ValidateDecisionCardSize(out.Card); err != nil {
				return out, err
			}
			_, err = tx.Exec(`INSERT INTO decision_cards(decision_id,session_id,status,created_at_ms,headline,recommendation,summary,options_json,evidence_json,context_qa_json,proposed_away_period) VALUES (?1,?2,'open',?3,?4,?5,?6,?7,?8,?9,?10)`, id, in.SessionID, now, p.Headline, p.Recommendation, p.Summary, opts, ev, qa, proposedAwayPeriod)
			if err != nil {
				return out, err
			}
		} else {
			return out, err
		}
		return out, nil
	})
}
func AppendDecisionContext(in AppendDecisionContextInput) (core.DecisionCard, error) {
	return submitDatabaseWrite("append decision context", func(c *Connection) (core.DecisionCard, error) { return appendDecisionContextWith(c, in) })
}
func appendDecisionContextWith(conn *Connection, in AppendDecisionContextInput) (core.DecisionCard, error) {
	return decisionTx(conn, func(tx *Transaction) (core.DecisionCard, error) {
		if strings.TrimSpace(in.RequestID) == "" {
			return core.DecisionCard{}, fmt.Errorf("request id required")
		}
		c, err := readDecision(tx, in.SessionID, in.DecisionID)
		if err != nil {
			return c, err
		}
		var exists bool
		if err = tx.QueryRow("SELECT EXISTS(SELECT 1 FROM decision_card_appends WHERE decision_id=?1 AND request_id=?2)", in.DecisionID, in.RequestID).Scan(&exists); err != nil || exists {
			return c, err
		}
		if c.Status != core.DecisionCardStatusOpen {
			return c, DecisionAlreadyResolvedError{c}
		}
		if len(in.Append.Evidence) == 0 && len(in.Append.ContextQA) == 0 {
			return c, fmt.Errorf("append context required")
		}
		if err = core.ValidateDecisionContext(in.Append.Evidence, in.Append.ContextQA); err != nil {
			return c, err
		}
		qaAssigned, err := core.AssignDecisionQAIDs(c.ContextQA, in.Append.ContextQA)
		if err != nil {
			return c, err
		}
		var nextSeq int64
		if err = tx.QueryRow("SELECT COALESCE(MAX(append_seq), 0) + 1 FROM decision_card_appends WHERE decision_id=?1", in.DecisionID).Scan(&nextSeq); err != nil {
			return c, err
		}
		c.Evidence = append(c.Evidence, in.Append.Evidence...)
		c.ContextQA = append(c.ContextQA, qaAssigned...)
		now := core.EpochMillis()
		c.UpdatedAtMs = max(c.UpdatedAtMs, now)
		ev, err := encode(in.Append.Evidence)
		if err != nil {
			return c, err
		}
		qa, err := encode(qaAssigned)
		if err != nil {
			return c, err
		}
		if err = core.ValidateDecisionCardSize(c); err != nil {
			return c, err
		}
		_, err = tx.Exec(`INSERT INTO decision_card_appends(decision_id,request_id,session_id,created_at_ms,append_seq,evidence_json,context_qa_json) VALUES (?1,?2,?3,?4,?5,?6,?7) ON CONFLICT(decision_id,request_id) DO NOTHING`, in.DecisionID, in.RequestID, in.SessionID, now, nextSeq, ev, qa)
		if err != nil {
			return c, err
		}
		return readDecision(tx, in.SessionID, in.DecisionID)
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
		if c.Status == core.DecisionCardStatusAnswered {
			return WithdrawDecisionOutcome{Status: "already_answered", Card: c}, nil
		}
		if c.Status == core.DecisionCardStatusOpen {
			now := core.EpochMillis()
			_, err = tx.Exec("UPDATE decision_cards SET status='withdrawn',resolved_at_ms=?1 WHERE decision_id=?2", now, id)
			if err != nil {
				return out, err
			}
			c.Status = core.DecisionCardStatusWithdrawn
			c.ResolvedAtMs = &now
		}
		return WithdrawDecisionOutcome{Status: "withdrawn", Card: c}, nil
	})
}
func RespondDecision(in RespondDecisionInput) (RespondDecisionOutcome, error) {
	out, err := submitDatabaseWrite("respond decision", func(c *Connection) (RespondDecisionOutcome, error) { return respondDecisionWith(c, in) })
	if err == nil && !out.Duplicate {
		NotifyMailboxOutboxChanged()
	}
	return out, err
}
func respondDecisionWith(conn *Connection, in RespondDecisionInput) (RespondDecisionOutcome, error) {
	return decisionTx(conn, func(tx *Transaction) (RespondDecisionOutcome, error) {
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
		switch in.Kind {
		case core.DecisionResponseKindOption:
			found := false
			for _, o := range c.Options {
				if o.ID == in.OptionID {
					found = true
					break
				}
			}
			if !found {
				return out, fmt.Errorf("invalid option")
			}
		case core.DecisionResponseKindNote:
			if in.OptionID != "" || strings.TrimSpace(in.Note) == "" {
				return out, fmt.Errorf("invalid note")
			}
		case core.DecisionResponseKindDismiss:
			if in.OptionID != "" || in.Note != "" {
				return out, fmt.Errorf("invalid dismissal")
			}
		default:
			return out, fmt.Errorf("invalid response kind")
		}
		now := core.EpochMillis()
		event := core.DecisionResponseMailboxEvent(c, in.Kind, in.OptionID, in.Note, now)
		if err := core.ValidateDecisionResponseBudget(event); err != nil {
			return out, err
		}
		encoded, err := core.SerdeJSON(event)
		if err != nil {
			return out, err
		}
		_, err = tx.Exec("UPDATE decision_cards SET status='answered',response_kind=?1,chosen_option_id=?2,response_note=?3,resolved_at_ms=?4 WHERE decision_id=?5", in.Kind, in.OptionID, in.Note, now, in.DecisionID)
		if err != nil {
			return out, err
		}
		_, err = EnqueueMailboxEventWith(tx, event.Key, in.SessionID, string(encoded), true, false)
		if err != nil {
			return out, err
		}
		c.Status = core.DecisionCardStatusAnswered
		c.ResponseKind = in.Kind
		c.ChosenOptionID = in.OptionID
		c.ResponseNote = in.Note
		c.ResolvedAtMs = &now
		return RespondDecisionOutcome{Card: c}, nil
	})
}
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
func loadOpenDecisionCardsWith(conn Queryer) ([]VisibleDecisionCard, error) {
	rows, err := conn.Query(`SELECT d.session_id,d.decision_id,s.state FROM decision_cards d JOIN sessions s ON s.session_id=d.session_id WHERE d.status='open' AND s.archived=0 AND s.state NOT IN ('closing','destroying','destroyed-with-data-loss','lost','error','startup-cleanup') ORDER BY d.created_at_ms DESC,d.decision_id ASC`)
	if err != nil {
		return nil, err
	}
	type row struct{ session, id, state string }
	var all []row
	for rows.Next() {
		var r row
		if err = rows.Scan(&r.session, &r.id, &r.state); err != nil {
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
		result = append(result, VisibleDecisionCard{Card: c, Suspended: r.state == "stopped"})
	}
	return result, nil
}
