// Resumable parsing of a live Mjolnir session.
//
// A live session's conversation is stored as transcript items, and an indexing
// pass used to read, decode and project every one of them even when the
// session had only grown at its end. The index now keeps a cursor with each
// live session's rows: the "frontier" position before which the stored items
// are trusted to be unchanged, and what the parse of those items produced.
// A later pass reads the cheap headers of all items, checks them against the
// cursor, and loads and projects only the items at or after the frontier.
//
// The cursor is stored by the indexer in the same row and transaction as the
// message rows it describes (brokksessionwiki.ResumableAdapter), so it cannot
// disagree with them. The adapter owns what it means.

package sessionwiki

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log/slog"
	"sort"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/brokksessionwiki"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/transcript"
)

// resumeCursor is what a parse of a live session leaves for the next one.
// Everything about the items before Frontier is fixed by the parse that wrote
// it; a later parse trusts it only while the digest of those items' headers
// still matches.
type resumeCursor struct {
	// ParseFormat, SummaryVersion and Reader name the rules that produced the
	// kept rows. A cursor from other rules is refused.
	ParseFormat    int64 `json:"parse_format"`
	SummaryVersion int64 `json:"summary_version"`
	Reader         int64 `json:"reader"`
	// Frontier is the position from which a parse reads items again. Items
	// below it are not read.
	Frontier uint64 `json:"frontier"`
	// Kept is the number of stored message rows made by items below Frontier
	// that are inside the context.
	Kept int `json:"kept"`
	// Digest is the digest of the headers of the items below Frontier.
	Digest string `json:"digest"`
	// ContextStart is the position of the newest context boundary below
	// Frontier, 0 for none.
	ContextStart uint64 `json:"context_start"`
	// NewestMs is the newest timestamp, in epoch milliseconds, of a message
	// below Frontier that is not a notice, counting messages a context reset
	// hides. Nil for none.
	NewestMs *int64 `json:"newest_ms,omitempty"`
	// FirstUser is the title text of the first in-context user message below
	// Frontier. Nil for none.
	FirstUser *string `json:"first_user,omitempty"`
	// Terminals is set when the session has an item whose text depends on
	// another item's terminal output; it is always parsed in full.
	Terminals bool `json:"terminals,omitempty"`
}

// currentResumeRules is a cursor's rule stamp as this build writes it.
func currentResumeRules() resumeCursor {
	return resumeCursor{
		ParseFormat:    sessionParseFormatVersion,
		SummaryVersion: int64(transcript.SummaryVersion),
		Reader:         brokksessionwiki.Reader,
	}
}

// headerDigest is the digest of the headers of the items with a position
// below frontier. headers are in position, stable id order.
func headerDigest(headers []store.TranscriptItemHeader, frontier uint64) string {
	end := sort.Search(len(headers), func(i int) bool { return headers[i].Position >= frontier })
	sum := sha256.New()
	var number [8]byte
	put := func(value uint64) {
		binary.BigEndian.PutUint64(number[:], value)
		sum.Write(number[:])
	}
	for _, header := range headers[:end] {
		put(uint64(len(header.StableID)))
		sum.Write([]byte(header.StableID))
		put(header.Position)
		if header.LatestContentEventOrdinal != nil {
			put(1)
			put(*header.LatestContentEventOrdinal)
		} else {
			put(0)
		}
		put(uint64(header.LastChangedAtMs))
		if header.Compacted {
			put(1)
		} else {
			put(0)
		}
	}
	return hex.EncodeToString(sum.Sum(nil))
}

// nextCursor is the cursor for the rows a parse through index writes. prior is
// the cursor the parse resumed from, nil for a parse in full. headers are the
// headers of every item of the session, which is also what the parse saw.
//
// The frontier is the last item's position, lowered to the first item that
// may still change in place: the newest items and running tools are the ones
// most likely to be rewritten, so they are read again.
func nextCursor(index *transcriptIndex[core.TerminalOutputRecord], prior *resumeCursor, headers []store.TranscriptItemHeader) resumeCursor {
	next := currentResumeRules()
	var oldFrontier uint64
	if prior != nil {
		next = *prior
		next.ParseFormat, next.SummaryVersion, next.Reader = currentResumeRules().ParseFormat, currentResumeRules().SummaryVersion, currentResumeRules().Reader
		oldFrontier = prior.Frontier
	}
	frontier := oldFrontier
	if len(headers) > 0 {
		frontier = headers[len(headers)-1].Position
		if index.firstUnsettled != nil {
			frontier = min(frontier, *index.firstUnsettled)
		}
		frontier = max(frontier, oldFrontier)
	}
	inContext := func(position uint64) bool { return index.contextStart == 0 || position > index.contextStart }
	next.Frontier = frontier
	next.Digest = headerDigest(headers, frontier)
	next.ContextStart = index.contextStart
	next.Terminals = next.Terminals || index.terminalState
	for _, entry := range index.messages {
		if entry.position >= frontier {
			break
		}
		if inContext(entry.position) {
			next.Kept++
			if next.FirstUser == nil && entry.message.Role == brokksessionwiki.RoleUser {
				text := truncateChars(entry.message.Text, 80)
				next.FirstUser = &text
			}
		}
		if ts := entry.message.Ts; !entry.notice && ts != nil && ts.Unix() > 0 {
			if ms := ts.UnixMilli(); next.NewestMs == nil || ms > *next.NewestMs {
				next.NewestMs = &ms
			}
		}
	}
	return next
}

// resumeTally counts how the live sessions parsed since the previous pass
// were parsed, and why each full parse was not a resume.
type resumeTally struct {
	resumed int
	full    map[string]int
}

func (t *resumeTally) note(reason string) {
	if reason == "" {
		t.resumed++
		return
	}
	if t.full == nil {
		t.full = map[string]int{}
	}
	t.full[reason]++
}

// flushResumeTally logs how the previous pass parsed and starts a new count.
// The adapter is asked for its store at the start of each pass.
func (a *MjolnirAdapter) flushResumeTally() {
	a.mu.Lock()
	tally := a.resumes
	a.resumes = resumeTally{}
	a.mu.Unlock()
	if tally.resumed == 0 && len(tally.full) == 0 {
		return
	}
	slog.Debug("SessionWiki parsed live Mjolnir sessions", "resumed", tally.resumed, "full", tally.full)
}

// databaseFile is the store file the adapter reads transcripts from.
func (a *MjolnirAdapter) databaseFile() string {
	if a.databasePath != nil {
		return *a.databasePath
	}
	return store.DatabasePath()
}

// liveTranscript is the conversation of a live session. When resumable, it
// also returns the cursor to store with the rows the parse produces, and
// resumes from committed when that still holds. The caller holds a.mu.
func (a *MjolnirAdapter) liveTranscript(sessionID string, committed []byte, resumable bool) (indexedTranscript, []byte, error) {
	if !resumable {
		transcribed, err := a.projectedTranscript(sessionID)
		return transcribed, nil, err
	}
	database := a.databaseFile()
	reason := "no cursor"
	if committed != nil {
		transcribed, cursor, refused, err := resumeProjected(database, sessionID, committed)
		if err != nil {
			return indexedTranscript{}, nil, err
		}
		if refused == "" {
			a.resumes.note("")
			return transcribed, cursor, nil
		}
		reason = refused
	}
	a.resumes.note(reason)
	tail, err := store.LoadMaterializedTranscriptTailFrom(database, sessionID, 0)
	if err != nil {
		return indexedTranscript{}, nil, fmt.Errorf("read the stored transcript of session %s: %w", sessionID, err)
	}
	if tail == nil {
		return indexedTranscript{}, nil, fmt.Errorf("no stored transcript for session %s", sessionID)
	}
	index := newProjectedIndex(sessionID, database)
	for _, item := range tail.Items {
		projectItem(index, item)
	}
	transcribed := finishProjected(index, tail.SessionTitle)
	next := nextCursor(index, nil, tail.Headers)
	encoded, err := json.Marshal(next)
	if err != nil {
		return indexedTranscript{}, nil, fmt.Errorf("encode the resume cursor of session %s: %w", sessionID, err)
	}
	return transcribed, encoded, nil
}

// resumeProjected parses a live session from the frontier of its committed
// cursor. When the cursor no longer describes the stored transcript it
// returns the reason as refused and the caller parses in full.
func resumeProjected(database string, sessionID string, committed []byte) (transcribed indexedTranscript, encoded []byte, refused string, err error) {
	var prior resumeCursor
	if err := json.Unmarshal(committed, &prior); err != nil {
		return indexedTranscript{}, nil, "unreadable cursor", nil
	}
	if rules := currentResumeRules(); prior.ParseFormat != rules.ParseFormat ||
		prior.SummaryVersion != rules.SummaryVersion || prior.Reader != rules.Reader {
		return indexedTranscript{}, nil, "other rules", nil
	}
	if prior.Terminals {
		return indexedTranscript{}, nil, "terminal output", nil
	}
	tail, err := store.LoadMaterializedTranscriptTailFrom(database, sessionID, prior.Frontier)
	if err != nil {
		return indexedTranscript{}, nil, "", fmt.Errorf("read the stored transcript of session %s: %w", sessionID, err)
	}
	if tail == nil {
		return indexedTranscript{}, nil, "", fmt.Errorf("no stored transcript for session %s", sessionID)
	}
	if headerDigest(tail.Headers, prior.Frontier) != prior.Digest {
		return indexedTranscript{}, nil, "kept items changed", nil
	}
	index := newProjectedIndex(sessionID, database)
	index.contextStart = prior.ContextStart
	for _, item := range tail.Items {
		projectItem(index, item)
	}
	if index.contextStart != prior.ContextStart {
		return indexedTranscript{}, nil, "context boundary", nil
	}
	if index.terminalState {
		return indexedTranscript{}, nil, "terminal output", nil
	}
	transcribed = finishProjected(index, tail.SessionTitle)
	next := nextCursor(index, &prior, tail.Headers)
	// The kept rows were made by items this parse did not read; carry what
	// the session shows from them.
	transcribed.kept = prior.Kept
	transcribed.keptFirstUser = prior.FirstUser
	if prior.NewestMs != nil {
		kept := time.UnixMilli(*prior.NewestMs).UTC()
		if transcribed.lastActivity == nil || kept.After(*transcribed.lastActivity) {
			transcribed.lastActivity = &kept
		}
	}
	encoded, err = json.Marshal(next)
	if err != nil {
		return indexedTranscript{}, nil, "", fmt.Errorf("encode the resume cursor of session %s: %w", sessionID, err)
	}
	return transcribed, encoded, "", nil
}
