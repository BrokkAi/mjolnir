// Port of mj-transcript/src/authorization.rs.
//
// Whole-message authorization evidence shared by workers and controllers.

package transcript

import (
	"cmp"
	"encoding/json"
	"errors"
	"iter"
	"math"
	"slices"
	"strings"

	"github.com/BrokkAi/acp-go/jsonvalue"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// Evidence is the authorization evidence of a materialized session.
func Evidence(session *core.MaterializedSession) (core.ContinuationEvidence, error) {
	return EvidenceFromItems(func(yield func(*core.TranscriptItem, error) bool) {
		for i := len(session.Transcript) - 1; i >= 0; i-- {
			if !yield(session.Transcript[i], nil) {
				return
			}
		}
	})
}

// EvidenceRefusal is evidence the items read refuse: the same items refuse
// it again, so only a changed transcript can lift it. A failure to read the
// items is no refusal.
type EvidenceRefusal struct{ reason error }

func (r *EvidenceRefusal) Error() string { return r.reason.Error() }

func (r *EvidenceRefusal) Unwrap() error { return r.reason }

// RefuseEvidence is the refusal of evidence for reason.
func RefuseEvidence(reason error) error { return &EvidenceRefusal{reason} }

// evidenceEntry is an admitted message and where its item began.
type evidenceEntry struct {
	position uint64
	message  core.EvidenceMessage
}

// EvidenceFromItems reads transcript items newest first by position; an
// error from the sequence ends the read with that error. Every refusal it
// decides itself is an EvidenceRefusal.
//
// The window is the newest whole real user messages that fit their budget,
// back to the last context boundary or /clear, and the replies among them,
// each placed where its item began: the transcript joins every fragment of
// a message ID into one item, so text a reply wrote before a later prompt
// stays before that prompt.
//
// The worker's history moves a reply last each time it draws text, so its
// last entry is the reply that drew last (ContextHistory.Assistant). The
// store does not keep which write of an item drew: an item's Seq is when it
// was last written, drawing or not, and its chunks are merged. Where the
// items began is when they drew only while no reply of the latest exchange
// was written after a later one began. The evidence is refused otherwise,
// and when a reply that began before the latest prompt was written after
// the latest exchange's first reply began, since its text after that prompt
// cannot be placed (#3203). Then the newest reply to begin is the turn's
// reply: it is kept, and other replies give way to it and to user messages,
// newest first.
func EvidenceFromItems(items iter.Seq2[*core.TranscriptItem, error]) (core.ContinuationEvidence, error) {
	// latest is set until the walk reaches the first real user message.
	latest := true
	// finals holds the turn's reply, the newest to begin, once read; floor
	// is where the oldest reply of the latest exchange read so far began.
	var floor uint64
	finals, ordinary, users := []evidenceEntry{}, []evidenceEntry{}, []evidenceEntry{}
	finalBytes, ordinaryBytes, userBytes := 0, 0, 0
	// ordinaryFull is set once an ordinary reply did not fit: older ones
	// give way too, so the kept replies are the newest.
	ordinaryFull := false
	assistantHistoryOmitted := false
	// cut is set when a budget stops the walk: replies older than the
	// oldest kept user message answered an evicted one and go with it.
	cut := false
	var failure error
walk:
	for item, err := range items {
		if err != nil {
			failure = err
			break
		}
		if core.IsContextBoundary(item.StableID) {
			break
		}
		switch body := item.Body.(type) {
		case core.TranscriptBodyUser:
			text := core.MaterializedContentText(body.Content)
			if !core.IsUserAuthoredMessage(&item.StableID, text) {
				continue
			}
			for _, value := range body.Content {
				if kind, ok := transcriptGetString(transcriptParseValue(value), "type"); !ok || kind != "text" {
					failure = RefuseEvidence(errors.New("authorization depends on non-text context"))
					break walk
				}
			}
			if command, _, ok := core.ContextCommandText(text); ok && command == core.ContextCommandClear {
				break walk
			}
			// A prompt that draws nothing is no message from the user: it
			// takes no budget and no place in the window.
			if core.VisibleTextBlank(text) {
				continue
			}
			text = core.TrimMiddle(text)
			latest = false
			// At most MaxMessages entries in all; the turn's reply needs
			// one, and other replies give way to user messages.
			if len(users)+len(finals) >= core.MaxMessages || userBytes+len(text) > core.UserBytes {
				cut = true
				break walk
			}
			userBytes += len(text)
			users = append(users, evidenceEntry{item.Position, core.EvidenceMessage{ID: item.StableID, Role: "user", Text: text}})
		case core.TranscriptBodyAgent:
			if body.Streaming {
				failure = RefuseEvidence(errors.New("assistant reply is still streaming"))
				break walk
			}
			// The worker's history takes a reply's text chunks alone
			// (RelaySnapshot.ApplySessionUpdate), so images, audio and
			// resources add nothing here either, and a reply without text
			// is no message (#3250).
			text := core.MaterializedReplyText(body.Chunks)
			if core.VisibleTextBlank(text) {
				continue
			}
			// A long reply is kept by its head and tail, as the worker keeps
			// it however it was chunked, so any one reply fits.
			text = core.TrimMiddle(text)
			entry := evidenceEntry{item.Position, core.EvidenceMessage{ID: item.StableID, Role: "assistant", Text: text}}
			// Written after a later reply began, it may have drawn after it:
			// a chunk that draws nothing cannot be told from one that draws.
			if len(finals) > 0 && item.Seq() >= floor {
				if latest {
					failure = RefuseEvidence(errors.New("a reply resumed after a later reply began may be the turn's reply"))
				} else {
					failure = RefuseEvidence(errors.New("a reply resumed across the latest prompt may be the turn's reply"))
				}
				break walk
			}
			if latest {
				floor = item.Position
				if len(finals) == 0 {
					finalBytes = len(text)
					finals = append(finals, entry)
					continue
				}
			}
			// Hold no more than could still fit; which fit is decided once
			// every user message is known.
			if ordinaryFull || finalBytes+ordinaryBytes+len(text) > core.AssistantBytes || len(finals)+len(ordinary) >= core.MaxMessages {
				ordinaryFull, assistantHistoryOmitted = true, true
				continue
			}
			ordinaryBytes += len(text)
			ordinary = append(ordinary, entry)
		default:
		}
	}
	if failure != nil {
		return core.ContinuationEvidence{}, failure
	}
	if cut {
		oldest := uint64(math.MaxUint64)
		if len(users) > 0 {
			oldest = users[len(users)-1].position
		}
		kept := slices.DeleteFunc(ordinary, func(e evidenceEntry) bool { return e.position < oldest })
		assistantHistoryOmitted = assistantHistoryOmitted || len(kept) < len(ordinary)
		ordinary = kept
	}
	// Other replies take the bytes the turn's reply leaves and the entries
	// user messages leave, newest first.
	room, bytes := core.MaxMessages-len(users)-len(finals), core.AssistantBytes-finalBytes
	for i, e := range ordinary {
		if i >= room || len(e.message.Text) > bytes {
			ordinary, assistantHistoryOmitted = ordinary[:i], true
			break
		}
		bytes -= len(e.message.Text)
	}
	entries := slices.Concat(users, finals, ordinary)
	slices.SortFunc(entries, func(a, b evidenceEntry) int {
		return cmp.Or(cmp.Compare(a.position, b.position), strings.Compare(a.message.ID, b.message.ID))
	})
	messages := make([]core.EvidenceMessage, 0, len(entries))
	for _, e := range entries {
		messages = append(messages, e.message)
	}
	evidence := core.ContinuationEvidence{Messages: messages, AssistantHistoryOmitted: assistantHistoryOmitted}
	if err := evidence.Validate(); err != nil {
		return core.ContinuationEvidence{}, RefuseEvidence(err)
	}
	return evidence, nil
}

// transcriptParseValue reads a stored JSON value in jsonvalue form; nil
// (JSON null) when it is not valid JSON.
func transcriptParseValue(raw json.RawMessage) any {
	value, err := jsonvalue.Parse(raw)
	if err != nil {
		return nil
	}
	return value
}
