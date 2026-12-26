package cli

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	transcripttext "github.com/BrokkAi/mjolnir/go/internal/transcript"
)

func trace(sessionID string, asJSON bool) error {
	if asJSON {
		speakEnglish()
	}
	return writeTrace(os.Stdout, core.CurrentDataLayout().Root(), sessionID, asJSON)
}

type traceRecord struct {
	// Worker stderr has no reliable timestamps and sorts first in file order.
	Time        time.Time `json:"time,omitzero"`
	SessionID   string    `json:"session_id"`
	Source      string    `json:"source"`
	Data        any       `json:"data"`
	DetailError string    `json:"detail_error,omitempty"`
}

func writeTrace(out io.Writer, dataDir, sessionID string, asJSON bool) error {
	if err := core.ValidateID("session", sessionID); err != nil {
		return err
	}
	db, err := store.LoadSessionTrace(core.DataLayoutAt(dataDir).Database(), sessionID)
	if err != nil {
		return err
	}
	logs, err := traceLogs(dataDir, sessionID)
	if err != nil {
		return err
	}

	// Keep each source's natural order for equal timestamps. Event sequence
	// numbers and transcript positions are independent counters.
	var records []traceRecord
	add := func(at time.Time, source string, data any) {
		records = append(records, traceRecord{Time: at.UTC(), SessionID: sessionID, Source: source, Data: data})
	}
	if db.CreatedAt != nil {
		add(*db.CreatedAt, "session", "created")
	}
	for i := range db.Events {
		add(time.UnixMilli(db.Events[i].RecordedAtMs), "event", &db.Events[i])
	}
	checkpointIDs := make(map[string]struct{})
	for i := range db.Transcript {
		entry := &db.Transcript[i]
		add(time.UnixMilli(entry.CreatedAtMs), "transcript", entry)
		if entry.Detail == nil && core.TranscriptBodyHasTrimmedDetail(entry.Body) {
			checkpointIDs[entry.StableID] = struct{}{}
		}
	}
	for i := range db.Notices {
		add(time.UnixMilli(db.Notices[i].CreatedAtMs), "notice", &db.Notices[i])
	}
	for i := range logs {
		add(logs[i].Time, "log", &logs[i])
	}
	if len(records) == 0 {
		return l10n.Errorf("no session %s", sessionID)
	}
	slices.SortStableFunc(records, func(a, b traceRecord) int { return a.Time.Compare(b.Time) })

	checkpointItems, checkpointErr := sessionruntime.LoadCheckpointToolDetails(core.DataLayoutAt(dataDir).SessionsDir(), sessionID, checkpointIDs)
	enc := json.NewEncoder(out)
	for _, record := range records {
		// Resolve one external body at a time, from the frame named by the
		// snapshot. Terminal output has its own timeline entry.
		if entry, ok := record.Data.(*store.TraceItem); ok {
			item := entry.TranscriptItem
			if frame := entry.Detail; frame != nil {
				body, err := store.ReadToolDetail(dataDir, sessionID, item.StableID, frame.Offset, frame.Len)
				if err != nil {
					record.DetailError = err.Error()
				} else {
					item.Body = body
				}
			} else if _, legacy := checkpointIDs[item.StableID]; legacy {
				candidate, found := checkpointItems[item.StableID]
				if found && candidate.Position == item.Position &&
					candidate.CreatedAtMs == item.CreatedAtMs && candidate.LastChangedAtMs == item.LastChangedAtMs &&
					core.TranscriptItemRole(candidate.Body) == core.TranscriptItemRole(item.Body) {
					item.Body = candidate.Body
				} else if checkpointErr != nil {
					record.DetailError = checkpointErr.Error()
				} else {
					record.DetailError = l10n.T("Full tool details are unavailable.")
				}
			}
			record.Data = &item
		}
		if asJSON {
			if err := enc.Encode(record); err != nil {
				return err
			}
		} else if err := record.writeText(out); err != nil {
			return err
		}
	}
	return nil
}

func (r traceRecord) writeText(out io.Writer) error {
	var text string
	switch v := r.Data.(type) {
	case string:
		text = v
	case *core.ApiEvent:
		payload, err := json.Marshal(v.Event)
		if err != nil {
			return err
		}
		text = fmt.Sprintf("#%d %s %s", v.Seq, v.Event.Kind(), payload)
	case *core.TranscriptItem:
		// Keep chat previews short enough to scan between diagnostics.
		// --json retains the whole item, including both timestamps.
		preview := core.BoundedOneLine(transcripttext.TranscriptItemDrawnTextIn(v, l10n.Current()), 160)
		text = fmt.Sprintf("#%d %s %s", v.Position, core.TranscriptItemRole(v.Body), preview)
		if v.LastChangedAtMs != v.CreatedAtMs {
			text += fmt.Sprintf(" (+%dms)", v.LastChangedAtMs-v.CreatedAtMs)
		}
	case *store.TraceNotice:
		notice := v.Text
		if v.Words != nil {
			notice = v.Words.In(l10n.Current())
		}
		text = v.CommandID + " " + notice
	case *traceLog:
		text = fmt.Sprintf("%s:%d %s", v.File, v.Line, v.Text)
	}
	if r.DetailError != "" {
		text += " [detail_error=" + r.DetailError + "]"
	}
	stamp := "-"
	if !r.Time.IsZero() {
		stamp = r.Time.Format("2006-01-02T15:04:05.000000Z")
	}
	line := strings.ReplaceAll(core.SanitizeTerminalText(text), "\n", `\n`)
	_, err := fmt.Fprintf(out, "%-27s %-10s %s\n", stamp, r.Source, line)
	return err
}
