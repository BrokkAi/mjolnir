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
	items := slices.Clone(session.Transcript)
	slices.SortFunc(items, newestWrittenFirst)
	return EvidenceFromItems(func(yield func(*core.TranscriptItem, error) bool) {
		for _, item := range items {
			if !yield(item, nil) {
				return
			}
		}
	})
}

// newestWrittenFirst orders items by when each was last written (Seq),
// newest first, as the store reads them (update_ordinal DESC, position
// DESC, stable_id DESC).
func newestWrittenFirst(a, b *core.TranscriptItem) int {
	return cmp.Or(cmp.Compare(b.Seq(), a.Seq()), cmp.Compare(b.Position, a.Position), strings.Compare(b.StableID, a.StableID))
}

// evidenceEntry is an admitted message and where its item began.
type evidenceEntry struct {
	position uint64
	message  core.EvidenceMessage
}

// EvidenceFromItems reads transcript items newest written first
// (newestWrittenFirst); an error from the sequence ends the read with that
// error.
//
// The write order only decides which replies the budget keeps: a reply that
// began early and resumed after others is the turn's reply and ranks ahead of
// them (#3149). Each kept message is then placed where its item began. The
// transcript joins every fragment of a message ID into one item, so neither
// the text a reply wrote before a later prompt nor which of its chunks last
// drew can be told apart; placing it by its start keeps text written before
// a prompt before that prompt, as the worker's history does.
func EvidenceFromItems(items iter.Seq2[*core.TranscriptItem, error]) (core.ContinuationEvidence, error) {
	entries := []evidenceEntry{}
	userBytes := 0
	assistantBytes := 0
	assistantHistoryOmitted := false
	// Whole recent assistant messages and the newest whole real user
	// messages that fit the budget, the same window the worker keeps live.
	// Never turn a clipped instruction into consent.
	//
	// When the read stops early, floor is where the window begins: entries
	// whose items began before it go. At a context boundary or /clear they
	// belong to the context before it and are not omitted history. At the
	// budget or the entry cap, replies older than the oldest kept user
	// message answered an evicted one and go with it.
	var floor *uint64
	boundary := false
	var failure error
	for item, err := range items {
		if err != nil {
			failure = err
			break
		}
		if core.IsContextBoundary(item.StableID) {
			floor, boundary = &item.Position, true
			break
		}
		var role, text string
		stop := false
		switch body := item.Body.(type) {
		case core.TranscriptBodyUser:
			text = core.MaterializedContentText(body.Content)
			if !core.IsUserAuthoredMessage(&item.StableID, text) {
				continue
			}
			for _, value := range body.Content {
				if kind, ok := transcriptGetString(transcriptParseValue(value), "type"); !ok || kind != "text" {
					failure = errors.New("authorization depends on non-text context")
					break
				}
			}
			if failure != nil {
				break
			}
			if command, _, ok := core.ContextCommandText(text); ok && command == core.ContextCommandClear {
				floor, boundary = &item.Position, true
				stop = true
				break
			}
			// A prompt that draws nothing is no message from the user: it
			// takes no budget and no place in the window.
			if core.VisibleTextBlank(text) {
				continue
			}
			text = core.TrimMiddle(text)
			if userBytes+len(text) > core.UserBytes {
				floor = oldestUserPosition(entries)
				stop = true
				break
			}
			userBytes += len(text)
			role = "user"
		case core.TranscriptBodyAgent:
			if body.Streaming {
				failure = errors.New("assistant reply is still streaming")
				break
			}
			text = core.MaterializedChunksText(body.Chunks)
			if core.VisibleTextBlank(text) {
				continue
			}
			// A long reply is kept by its head and tail, as the worker keeps
			// it however it was chunked, so the final reply always fits.
			text = core.TrimMiddle(text)
			if assistantHistoryOmitted || assistantBytes+len(text) > core.AssistantBytes {
				assistantHistoryOmitted = true
				continue
			}
			assistantBytes += len(text)
			role = "assistant"
		default:
			continue
		}
		if failure != nil || stop {
			break
		}
		if len(entries) >= core.MaxMessages {
			floor = oldestUserPosition(entries)
			break
		}
		entries = append(entries, evidenceEntry{item.Position, core.EvidenceMessage{ID: item.StableID, Role: role, Text: text}})
	}
	if failure != nil {
		return core.ContinuationEvidence{}, failure
	}
	if floor != nil {
		kept := entries[:0]
		for _, e := range entries {
			if e.position > *floor || !boundary && e.position == *floor {
				kept = append(kept, e)
			}
		}
		assistantHistoryOmitted = assistantHistoryOmitted || !boundary && len(kept) < len(entries)
		entries = kept
	}
	slices.SortFunc(entries, func(a, b evidenceEntry) int {
		return cmp.Or(cmp.Compare(a.position, b.position), strings.Compare(a.message.ID, b.message.ID))
	})
	messages := make([]core.EvidenceMessage, 0, len(entries))
	for _, e := range entries {
		messages = append(messages, e.message)
	}
	evidence := core.ContinuationEvidence{Messages: messages, AssistantHistoryOmitted: assistantHistoryOmitted}
	if err := evidence.Validate(); err != nil {
		return core.ContinuationEvidence{}, err
	}
	return evidence, nil
}

// oldestUserPosition is where the oldest kept user message began; past
// every position when none is kept, so every entry goes.
func oldestUserPosition(entries []evidenceEntry) *uint64 {
	oldest := uint64(math.MaxUint64)
	for _, e := range entries {
		if e.message.Role == "user" {
			oldest = min(oldest, e.position)
		}
	}
	return &oldest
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
