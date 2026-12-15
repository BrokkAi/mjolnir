// Port of mj-tui/src/wiki_sync.rs.
//
// Sync episodes outlive individual debounced queries.

package tui

import (
	"fmt"
	"math"
	"reflect"
	"strings"

	"github.com/BrokkAi/mjolnir/go/internal/chat"
	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
)

// filledBlocks is how many of width progress blocks done of total fills;
// all of them when total is zero.
func filledBlocks(done int, total int, width int) int {
	if total == 0 {
		return width
	}
	return min(done*width/total, width)
}

// SyncEpisode is one session-index sync the dashboard is waiting on.
type SyncEpisode struct {
	ID uint64
	// Status is nil until the daemon first answers.
	Status *client.DaemonResult[client.WikiSyncStatus]
}

func (e *SyncEpisode) waiting() bool {
	if e.Status == nil || e.Status.Err != nil {
		return false
	}
	status := e.Status.Ok
	return status.Target != nil && status.Started < *status.Target
}

// failure is why the sync failed, as the daemon reported it; ok is false
// unless it failed.
func (e *SyncEpisode) failure() (string, bool) {
	if e.Status == nil {
		return "", false
	}
	if e.Status.Err != nil {
		return *e.Status.Err, true
	}
	status := &e.Status.Ok
	if status.Target != nil && status.Finished >= *status.Target && status.Successful < *status.Target {
		if failed, ok := status.Outcome.(client.WikiSyncOutcomeFailed); ok {
			return failed.Reason, true
		}
	}
	return "", false
}

// Label is the episode's progress sentence; ok is false once the sync
// finished successfully.
func (e *SyncEpisode) Label() (string, bool) {
	if e.Status == nil {
		return l10n.T("Syncing session index…"), true
	}
	if cause, failed := e.failure(); failed {
		return l10n.F("Index sync failed: %s", cause), true
	}
	status := &e.Status.Ok
	if status.Target != nil && status.Finished >= *status.Target {
		return "", false
	}
	if e.waiting() {
		return l10n.T("Waiting for session index sync…"), true
	}
	progress := status.Running
	if progress == nil || progress.Tool == "" {
		return l10n.T("Syncing session index…"), true
	}
	if progress.Total == nil {
		return l10n.F("Scanning %s", progress.Tool), true
	}
	total := *progress.Total
	blocks := filledBlocks(progress.Done, total, 10)
	return l10n.F(
		"Syncing %s %d/%d ▕%s%s▏ %d/%d",
		progress.Tool,
		progress.Adapter,
		progress.Adapters,
		strings.Repeat("█", blocks),
		strings.Repeat("░", 10-blocks),
		progress.Done,
		total,
	), true
}

func (e *SyncEpisode) Scanning() bool {
	if e.waiting() {
		return true
	}
	if e.Status == nil {
		return true
	}
	if e.Status.Err != nil {
		return false
	}
	status := &e.Status.Ok
	if status.Target != nil && status.Finished >= *status.Target {
		return false
	}
	return status.Running == nil || status.Running.Total == nil
}

func (e *SyncEpisode) LineFitting(spinner core.SpinnerStyle, width int) (chat.Line, bool) {
	full, ok := e.Line(spinner)
	if !ok {
		return chat.Line{}, false
	}
	if full.Width() <= width {
		return full, true
	}
	var short string
	if cause, failed := e.failure(); failed {
		// Keep the actionable cause, rather than spending a narrow row on its prefix.
		short = cause
	} else if !e.waiting() && e.Status != nil && e.Status.Err == nil &&
		e.Status.Ok.Running != nil && e.Status.Ok.Running.Total != nil {
		progress := e.Status.Ok.Running
		total := *progress.Total
		counts := fmt.Sprintf("%d/%d", progress.Done, total)
		blocks := min(max(width-(len(counts)+3), 0), 10)
		if blocks == 0 {
			short = counts
		} else {
			filled := filledBlocks(progress.Done, total, blocks)
			short = fmt.Sprintf(
				"▕%s%s▏ %s",
				strings.Repeat("█", filled),
				strings.Repeat("░", blocks-filled),
				counts,
			)
		}
	} else {
		return chat.TruncateLineToWidth(full, width), true
	}
	return chat.TruncateLineToWidth(chat.RawLine(short), width), true
}

func (e *SyncEpisode) Line(spinner core.SpinnerStyle) (chat.Line, bool) {
	label, ok := e.Label()
	if !ok {
		return chat.Line{}, false
	}
	var spans []chat.Span
	if e.Scanning() {
		spans = append(spans, chat.CompactSpan(spinner, chat.ElapsedMs()), chat.RawSpan(" "))
	}
	spans = append(spans, chat.RawSpan(label))
	return chat.LineFrom(spans...), true
}

func (d *DashboardState) WikiSyncEpisode(dialog bool) (uint64, bool) {
	if dialog {
		if resume := resumeDialog(d.mode); resume != nil {
			return resume.sync.ID, true
		}
		return 0, false
	}
	if sync := d.sessionsText.Get().sync; sync != nil {
		return sync.ID, true
	}
	return 0, false
}

// ApplyWikiSync records a sync status answer (err is Rust's Err(String)) and
// returns true exactly when the caller should rerun the current query.
func (d *DashboardState) ApplyWikiSync(dialog bool, episode uint64, status client.WikiSyncStatus, err error) bool {
	var sync *SyncEpisode
	if dialog {
		if resume := resumeDialogMut(&d.mode); resume != nil {
			sync = &resume.sync
		}
	} else {
		sync = d.sessionsText.Mut().sync
	}
	if sync == nil || sync.ID != episode {
		return false
	}
	var result client.DaemonResult[client.WikiSyncStatus]
	finished := false
	if err != nil {
		result = client.DaemonErr[client.WikiSyncStatus](err.Error())
	} else {
		result = client.DaemonOk(status)
		if status.Target != nil && status.Finished >= *status.Target && status.Successful >= *status.Target {
			// A publication with unchanged sync fields is a completed
			// backfill. A version gap can hide one among coalesced updates.
			idle := status.Running == nil && status.Requested <= status.Finished
			newlyCovered := sync.Status == nil || sync.Status.Err != nil || sync.Status.Ok.Successful < *status.Target
			changedWithoutProgress := false
			if sync.Status != nil && sync.Status.Err == nil {
				previous := sync.Status.Ok
				if status.Version > previous.Version {
					changedWithoutProgress = status.Version-previous.Version > 1 ||
						previous.Requested == status.Requested && previous.Started == status.Started &&
							previous.Finished == status.Finished && previous.Successful == status.Successful &&
							reflect.DeepEqual(previous.Running, status.Running)
				}
			}
			finished = idle || newlyCovered || changedWithoutProgress
		}
	}
	sync.Status = &result
	return finished
}

// RefreshSessionsTextSearch reruns the Sessions filter's conversation search
// after a sync; ok is false when no text was asked.
func (d *DashboardState) RefreshSessionsTextSearch() (requestID uint64, query string, ok bool) {
	if d.sessionsText.Get().asked == "" {
		return 0, "", false
	}
	text := d.sessionsText.Mut()
	text.requestID++
	refresh := SessionsTextQuerySyncRefresh
	text.pending = &refresh
	return text.requestID, text.asked, true
}

func (d *DashboardState) sessionsSyncLine(width int) (chat.Line, bool) {
	text := d.sessionsText.Get()
	if text.sync == nil {
		return chat.Line{}, false
	}
	if line, ok := text.sync.LineFitting(d.config.Get().Spinner, width); ok {
		return line, true
	}
	if text.isPending() {
		return chat.RawLine(l10n.T("Searching…")), true
	}
	return chat.Line{}, false
}

func (d *DashboardState) sessionsSyncLabel() (string, bool) {
	line, ok := d.sessionsSyncLine(math.MaxUint16)
	if !ok {
		return "", false
	}
	return line.String(), true
}
