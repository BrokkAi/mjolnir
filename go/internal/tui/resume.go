// Port of mj-tui/src/resume.rs.

// The resume dialog: the one surface that lists sessions which are not live.
//
// Its Hel tab lists Hel's own stopped, lost, and destroyed records. Its Import
// tab lists native sessions scanned out of each harness home. A Hel record and
// the native session it was imported from are the same conversation, so the
// native copy is omitted: the Hel record carries the checkpoint and durable
// queue.
//
// Nothing here reads the filesystem. Native scans arrive from background tasks
// as ImportProfileOption updates, and the merge below is a pure function over
// what has already been received.
//
// Rust shares the scan results, previews and hits behind Arc so a
// confirmation can copy the dialog cheaply, and copies on write
// (Arc::make_mut). The Go slices and maps below are shared the same way when
// a ResumeDialog value is copied, so code that changes one replaces it with
// a changed copy rather than mutating it in place. Rust's RefCell and Cell
// fields are plain fields mutated through the dialog's pointer.

package tui

import (
	"cmp"
	"fmt"
	"iter"
	"maps"
	"math"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	tea "charm.land/bubbletea/v2"
	uv "github.com/charmbracelet/ultraviolet"

	"github.com/BrokkAi/mjolnir/go/internal/chat"
	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"github.com/BrokkAi/mjolnir/go/internal/mjimport/nativeparser"
	"github.com/BrokkAi/mjolnir/go/internal/wiretypes"
)

// localOrigin is the origin shown for a native session that has never run
// under Hel.
const localOrigin = "local"

// previewScrollRows is how many rows one wheel notch moves the preview pane,
// matching the chat transcript's step.
const previewScrollRows = 3

// ResumeFocus names the resume dialog's controls.
type ResumeFocus int

const (
	ResumeFocusTabs ResumeFocus = iota
	ResumeFocusSearch
	ResumeFocusSessions
	ResumeFocusPreviousHit
	ResumeFocusNextHit
	ResumeFocusCancel
	ResumeFocusDestroy
	ResumeFocusCopyID
	ResumeFocusOpen
	// ResumeFocusUserOnly is the "User messages only" checkbox under the
	// search box. It is declared right after the search box, so Tab reaches
	// it there whatever its value here.
	ResumeFocusUserOnly
	ResumeFocusSort
)

// ResumeTab is one tab of the resume dialog's strip.
type ResumeTab int

const (
	// ResumeTabLive lists sessions running right now, in every workspace.
	// Enter goes to one instead of recovering it, so this is the only tab
	// listing sessions the dashboard already holds.
	ResumeTabLive ResumeTab = iota
	ResumeTabHel
	ResumeTabImport
	// ResumeTabArchive lists sessions the history index kept after the tool
	// that ran them deleted its own copy. They have no checkpoint; Enter restores
	// one into a new session.
	ResumeTabArchive
)

// resumeTabCount is Rust's `ResumeTab::COUNT`: how many tabs the strip has.
// The arrow keys wrap around it and the per-tab hit counts are one entry
// each, so both follow the tab list.
const resumeTabCount = 4

func (t ResumeTab) index() int { return int(t) }

func (t ResumeTab) wikiSearchTab() client.WikiSearchTab {
	switch t {
	case ResumeTabHel:
		return client.WikiSearchTabSuspended
	case ResumeTabImport:
		return client.WikiSearchTabImport
	case ResumeTabArchive:
		return client.WikiSearchTabArchived
	default:
		return ""
	}
}

func resumeTabFromIndex(index int) ResumeTab {
	switch index {
	case 0:
		return ResumeTabLive
	case 1:
		return ResumeTabHel
	case 2:
		return ResumeTabImport
	default:
		return ResumeTabArchive
	}
}

func (t ResumeTab) includes(row *ResumeRow) bool {
	switch t {
	case ResumeTabLive:
		return row.key.Kind == ResumeRowKeyKindLive
	case ResumeTabHel:
		return row.key.Kind == ResumeRowKeyKindHel
	case ResumeTabImport:
		return row.key.Kind == ResumeRowKeyKindNative
	case ResumeTabArchive:
		return row.key.Kind == ResumeRowKeyKindArchive
	}
	return false
}

// ResumeRowKeyKind is the variant of a ResumeRowKey.
type ResumeRowKeyKind int

const (
	// ResumeRowKeyKindLive is a session running right now, keyed by its Hel
	// session id.
	ResumeRowKeyKindLive ResumeRowKeyKind = iota
	// ResumeRowKeyKindHel is a Hel session record, keyed by its Hel session
	// id.
	ResumeRowKeyKindHel
	// ResumeRowKeyKindNative is a native session with no Hel record, keyed by
	// harness and native id.
	ResumeRowKeyKindNative
	// ResumeRowKeyKindArchive is an archived session that lives only in the
	// history index, keyed by its history index id.
	ResumeRowKeyKindArchive
)

// ResumeRowKey is the identity of one row, stable across rescans so the
// selection survives an incremental scan update.
//
// Rust's enum is a kind and its fields: ID is the Hel session id (Live,
// Hel), the native session id (Native) or the history index id (Archive), and
// Harness is set only on a Native key. The struct is comparable, so == is
// Rust's derived PartialEq; compare is its derived Ord.
type ResumeRowKey struct {
	Kind    ResumeRowKeyKind
	Harness core.HarnessKind
	ID      string
}

func resumeRowKeyLive(sessionID string) ResumeRowKey {
	return ResumeRowKey{Kind: ResumeRowKeyKindLive, ID: sessionID}
}

func resumeRowKeyHel(sessionID string) ResumeRowKey {
	return ResumeRowKey{Kind: ResumeRowKeyKindHel, ID: sessionID}
}

func resumeRowKeyNative(harness core.HarnessKind, nativeSessionID string) ResumeRowKey {
	return ResumeRowKey{Kind: ResumeRowKeyKindNative, Harness: harness, ID: nativeSessionID}
}

func resumeRowKeyArchive(wikiID string) ResumeRowKey {
	return ResumeRowKey{Kind: ResumeRowKeyKindArchive, ID: wikiID}
}

// compare is Rust's derived Ord: by variant, then by the variant's fields
// (a Native key's harness in declaration order, then its id).
func (k ResumeRowKey) compare(other ResumeRowKey) int {
	if k.Kind != other.Kind {
		if k.Kind < other.Kind {
			return -1
		}
		return 1
	}
	if k.Kind == ResumeRowKeyKindNative {
		left, right := core.HarnessKindOrdinal(k.Harness), core.HarnessKindOrdinal(other.Harness)
		if left != right {
			if left < right {
				return -1
			}
			return 1
		}
	}
	return strings.Compare(k.ID, other.ID)
}

// GoString is Rust's derived Debug for the key, which the dialog uses as the
// list's identity. It names a Native key's harness by its wire value.
func (k ResumeRowKey) GoString() string {
	switch k.Kind {
	case ResumeRowKeyKindLive:
		return fmt.Sprintf("Live(%q)", k.ID)
	case ResumeRowKeyKindHel:
		return fmt.Sprintf("Hel(%q)", k.ID)
	case ResumeRowKeyKindNative:
		return fmt.Sprintf("Native(%s, %q)", k.Harness, k.ID)
	default:
		return fmt.Sprintf("Archive(%q)", k.ID)
	}
}

// ResumeRowStatus is what selecting the row does, and whether it may be
// selected at all.
type ResumeRowStatus int

const (
	// ResumeRowStatusRunning is a session the dashboard is already running:
	// Enter goes to it.
	ResumeRowStatusRunning ResumeRowStatus = iota
	// ResumeRowStatusResumable is a checkpointed Hel record: Enter opens the
	// resume wizard.
	ResumeRowStatusResumable
	// ResumeRowStatusImportable is a native session Hel has never adopted:
	// Enter imports it.
	ResumeRowStatusImportable
	// ResumeRowStatusRestorable means only the history index's copy is left:
	// Enter restores it into a new session carrying a summary of the old
	// transcript.
	ResumeRowStatusRestorable
	// ResumeRowStatusLost: the target vanished without a verified
	// checkpoint. The controller discards such a record as soon as it writes
	// it, so this row is seen only when that automatic discard failed and
	// left the record behind.
	ResumeRowStatusLost
	// ResumeRowStatusDataLoss: force-destroyed by an older build. There is
	// nothing left to restore, and, as with ResumeRowStatusLost, the row is
	// seen only when the automatic discard of the leftover record failed.
	ResumeRowStatusDataLoss
)

func (s ResumeRowStatus) isRecoverable() bool {
	switch s {
	case ResumeRowStatusRunning, ResumeRowStatusResumable, ResumeRowStatusImportable, ResumeRowStatusRestorable:
		return true
	default:
		return false
	}
}

// warning is the short marker shown in the origin column, sized to fit
// beside it.
func (s ResumeRowStatus) warning() (string, bool) {
	var what string
	switch s {
	case ResumeRowStatusLost:
		what = l10n.T("lost")
	case ResumeRowStatusDataLoss:
		what = l10n.T("data lost")
	default:
		return "", false
	}
	return fmt.Sprintf("%s %s", chat.ThemeGlyphs().Warning, what), true
}

// explanation is why the row cannot be resumed, in full, for the details
// line and the notice a rejected Enter leaves behind.
func (s ResumeRowStatus) explanation() (string, bool) {
	switch s {
	case ResumeRowStatusLost:
		return l10n.T("lost without a verified checkpoint"), true
	case ResumeRowStatusDataLoss:
		return l10n.T("force-destroyed; nothing is left to restore"), true
	case ResumeRowStatusRunning, ResumeRowStatusResumable, ResumeRowStatusImportable, ResumeRowStatusRestorable:
		return "", false
	}
	return "", false
}

// ResumeRow is one row of the resume dialog.
type ResumeRow struct {
	key         ResumeRowKey
	profileID   string
	title       string
	titleSuffix string
	// origin is where the session ran and the project it opened directly,
	// matching the live one-line summary. Native sessions use
	// `local/<project>` because Hel has not chosen their import destination
	// yet. A stored target missing from config is shown verbatim because its
	// kind is no longer known. A Live row carries its workspace's name
	// instead: the question about a running session is where to find it.
	origin         string
	details        string
	lastActivityMs int64
	status         ResumeRowStatus
	publication    *core.PublicationState
	// nativelyArchived is reported by the native harness. This metadata is
	// informational only; it does not affect visibility or dispatch a
	// provider write.
	nativelyArchived  bool
	retryUpgrade      bool
	unavailableReason *string
	// missingGitRepo is unavailableReason's cause when the session's directory
	// is in no Git repository.
	missingGitRepo bool
	// moveRecovery is a retained failed/cancelled Move for this record, when
	// recovery is possible. The dialog turns Enter into an explicit recovery
	// choice.
	moveRecovery *core.MoveOperation
	// wikiMatch is the history index session a search matched to this live row,
	// so the preview can show the same transcript the hit came from.
	wikiMatch *string
	// wikiProfile is the harness profile the index says an archived session
	// ran under, when it carries one. Restore opens the wizard on it.
	wikiProfile *string
	// wikiTarget is the target template the index says an archived session
	// ran on, when it carries one. Restore opens the wizard on it.
	wikiTarget *string
}

func (r *ResumeRow) sessionID() (string, bool) {
	switch r.key.Kind {
	case ResumeRowKeyKindLive, ResumeRowKeyKindHel:
		return r.key.ID, true
	case ResumeRowKeyKindNative, ResumeRowKeyKindArchive:
		return "", false
	}
	return "", false
}

// wikiID is the history index session this row previews, which an archived
// row always has and a live row has when a search matched it.
func (r *ResumeRow) wikiID() (string, bool) {
	if r.key.Kind == ResumeRowKeyKindArchive {
		return r.key.ID, true
	}
	if r.wikiMatch != nil {
		return *r.wikiMatch, true
	}
	return "", false
}

// ResumeDialog is the open resume dialog.
type ResumeDialog struct {
	importRevision uint64
	importCache    *resumeImportCache
	discoveryID    uint64
	profileScanID  uint64
	sync           SyncEpisode
	// profiles holds the native scan results, one entry per configured
	// profile. Entries appear immediately as placeholders and fill in as
	// background scans report.
	//
	// A harness home holds thousands of sessions, and the dialog is copied
	// whenever a confirmation interrupts it, so the scan results are shared
	// rather than duplicated (replace the slice to change it).
	profiles []ImportProfileOption
	tab      ResumeTab
	// liveState is the state the Live tab is narrowed to, or nil for all.
	// Ignored on the other tabs, which list sessions that have no current
	// state.
	liveState *SessionStateFilter
	selected  *ResumeRowKey
	rowIndex  int
	search    chat.TextInput
	// userOnly restricts every search this dialog runs to messages whose
	// role is user. It lives and dies with the dialog.
	userOnly bool
	// mostRecent orders search results by activity instead of match rank.
	// It lives and dies with the dialog, defaulting to best match.
	mostRecent bool
	form       chat.Dialog[ResumeFocus]
	openedAt   time.Time
	// rowsQuery is the inputs the displayed rows answer. Row actions act
	// only when it matches the dialog's current inputs, so Enter right
	// after typing cannot open a match of the previous query. nil until a
	// build has been applied.
	rowsQuery *resumeRowsInputs
	// focusListOnArrival: when an answer fills a list that was empty when
	// focus was settled, focus moves to the list unless the person has since
	// moved it.
	focusListOnArrival bool
	// wiki is the newest search results, or the most recent sessions before
	// anything has been typed. Shared rather than copied: a confirmation
	// clones the whole dialog.
	wiki []client.WikiRow
	// wikiRequestID is the search this dialog last asked for. A result that
	// names an older request is stale and dropped.
	wikiRequestID uint64
	wikiSearch    WikiSearchState
	// liveSearch is the live conversation answer for the same query
	// generation. It is independent of the limited history page and its
	// failures.
	liveSearch LiveSearchState
	// previews are briefings already fetched, by history index id, for the
	// dialog's life.
	previews map[string]string
	// previewPending is the briefing being fetched now, so one selection asks
	// only once.
	previewPending *string
	// hits are matching passages already fetched, by history index id and
	// query. A different query over the same session is a different answer.
	hits map[PreviewKey]client.WikiHitTranscript
	// hitsPending is the passages being fetched now, so one selection asks
	// only once.
	hitsPending *PreviewKey
	// previewScroll is the first wrapped row the preview pane shows.
	previewScroll int
	// previewScrollbar is the pointer gesture state for the preview's shared
	// vertical scrollbar.
	previewScrollbar chat.ScrollbarDrag
	// previewHit is which hit of the shown transcript the pane is sitting on,
	// so `n` and `N` move from where the reader is.
	previewHit int
	// previewKey is the history index session and query the scroll offset
	// belongs to. Either one changing starts the pane at the top, or at the
	// new query's first hit.
	previewKey *PreviewKey
	// history is what the daemon said about stopped sessions when the dialog
	// opened. The runtime feed carries only live sessions, so the Mjolnir tab
	// and the import de-duplication wait for this answer.
	history HistoryLoad
	// opening is the Mjolnir row whose record is being fetched to open the
	// wizard.
	opening *string
}

// HistoryLoad is the dialog's request for stopped sessions.
//
//sumtype:decl
type HistoryLoad interface {
	isHistoryLoad()
}

// HistoryLoadLoading: the daemon has not answered yet.
type HistoryLoadLoading struct{}

// HistoryLoadLoaded is the daemon's answer, shared between copies of the
// dialog.
type HistoryLoadLoaded struct{ Value *ResumeHistory }

// HistoryLoadFailed is why the daemon could not list stopped sessions.
type HistoryLoadFailed struct{ Value string }

func (HistoryLoadLoading) isHistoryLoad() {}
func (HistoryLoadLoaded) isHistoryLoad()  {}
func (HistoryLoadFailed) isHistoryLoad()  {}

// ResumeHistory is the daemon's answer about stopped sessions, as the dialog
// keeps it.
type ResumeHistory struct {
	// candidates has one row for each inactive top-level session, by id.
	candidates map[string]client.ResumeCandidate
	// adopted are native sessions that a record held when the dialog opened,
	// live or not.
	adopted map[core.NativeIdentity]struct{}
	// localCheckoutRoots are local checkouts Mjolnir created for its
	// sessions.
	localCheckoutRoots []string
	// moves are durable moves of the listed sessions, for "move needs
	// recovery" marks.
	moves map[string]core.MoveOperation
}

// resumeHistoryFrom is Rust's `From<ResumeCandidates> for ResumeHistory`.
func resumeHistoryFrom(answer client.ResumeCandidates) ResumeHistory {
	history := ResumeHistory{
		candidates:         make(map[string]client.ResumeCandidate, len(answer.Candidates)),
		adopted:            make(map[core.NativeIdentity]struct{}, len(answer.AdoptedNativeSessions)),
		localCheckoutRoots: answer.LocalCheckoutRoots,
		moves:              make(map[string]core.MoveOperation, len(answer.Moves)),
	}
	for _, candidate := range answer.Candidates {
		history.candidates[candidate.SessionID] = candidate
	}
	for _, pair := range answer.AdoptedNativeSessions {
		history.adopted[core.NativeIdentityKey(pair.First, pair.Second)] = struct{}{}
	}
	for _, operation := range answer.Moves {
		history.moves[operation.Selection.SessionID] = operation
	}
	return history
}

// WikiSearchState keeps prior rows while visibly refreshing the same query
// after a sync.
//
//sumtype:decl
type WikiSearchState interface {
	isWikiSearchState()
}

type WikiSearchStatePending struct{}
type WikiSearchStateAnswered struct{ Value client.WikiStatus }
type WikiSearchStateRefreshing struct{ Value client.WikiStatus }
type WikiSearchStateFailed struct{ Value string }

func (WikiSearchStatePending) isWikiSearchState()    {}
func (WikiSearchStateAnswered) isWikiSearchState()   {}
func (WikiSearchStateRefreshing) isWikiSearchState() {}
func (WikiSearchStateFailed) isWikiSearchState()     {}

// wikiSearchStateStatus is Rust's `WikiSearchState::status`.
func wikiSearchStateStatus(state WikiSearchState) (client.WikiStatus, bool) {
	switch state := state.(type) {
	case WikiSearchStateAnswered:
		return state.Value, true
	case WikiSearchStateRefreshing:
		return state.Value, true
	case WikiSearchStatePending, WikiSearchStateFailed:
		return client.WikiStatus{}, false
	}
	return client.WikiStatus{}, false
}

// LiveSearchState is the live conversation search for the dialog's query.
// Each matching session id maps to its zero-based position in the ranked answer.
//
//sumtype:decl
type LiveSearchState interface {
	isLiveSearchState()
}

type LiveSearchStatePending struct{}
type LiveSearchStateAnswered struct{ Value map[string]int }
type LiveSearchStateRefreshing struct{ Value map[string]int }
type LiveSearchStateFailed struct{ Value string }

func (LiveSearchStatePending) isLiveSearchState()    {}
func (LiveSearchStateAnswered) isLiveSearchState()   {}
func (LiveSearchStateRefreshing) isLiveSearchState() {}
func (LiveSearchStateFailed) isLiveSearchState()     {}

func liveSearchStateRank(state LiveSearchState, sessionID string) (int, bool) {
	switch state := state.(type) {
	case LiveSearchStateAnswered:
		rank, ok := state.Value[sessionID]
		return rank, ok
	case LiveSearchStateRefreshing:
		rank, ok := state.Value[sessionID]
		return rank, ok
	default:
		return 0, false
	}
}

func liveSearchStateMatches(state LiveSearchState, sessionID string) bool {
	_, ok := liveSearchStateRank(state, sessionID)
	return ok
}

// resumeDialog is the open resume dialog, including one held under the
// destroy confirmation it opened; nil otherwise.
func resumeDialog(mode Mode) *ResumeDialog {
	open, _ := openMode[ModeResumeDialog](mode)
	return open.ResumeDialog
}

// resumeDialogMut is resumeDialog for a caller that changes the dialog in
// place.
func resumeDialogMut(mode *Mode) *ResumeDialog {
	return resumeDialog(*mode)
}

// PreviewKey is what the preview pane is showing: a history index session, and
// the query whose passages are shown in it (Rust's `(String, String)`). The
// query is empty when the pane is showing the briefing instead. UserOnly is
// part of the identity: the same query with the filter toggled anchors its
// passages differently, so a cached answer must never serve both.
type PreviewKey struct {
	WikiID   string
	Query    string
	UserOnly bool
}

func (d *ResumeDialog) focused() ResumeFocus {
	if focused, ok := d.form.Focused(); ok {
		return focused
	}
	return ResumeFocusSessions
}

// countsCurrent is whether the hit counts the dashboard holds answer this
// dialog's query and filter. One build counts every tab, so a tab switch
// alone leaves them current.
func (d *ResumeDialog) countsCurrent() bool {
	if d.rowsQuery == nil {
		return false
	}
	answered := d.rowsQuery
	return answered.profileScanID == d.profileScanID && answered.openedAt.Equal(d.openedAt) && answered.search == d.search.String() &&
		answered.userOnly == d.userOnly &&
		(answered.liveState == nil) == (d.liveState == nil) &&
		(answered.liveState == nil || *answered.liveState == *d.liveState)
}

func (d *ResumeDialog) prepare(rows []ResumeRow, identity string) {
	form := &d.form
	form.BeginUpdate()
	form.DeclareWithEnabled(
		ResumeFocusTabs,
		chat.ControlKindTabs{Len: resumeTabCount, Selected: d.tab.index()},
		true,
	)
	form.DeclareWithEnabled(ResumeFocusSearch, chat.ControlKindTextField{}, d.searchEnabled())
	form.DeclareWithEnabled(ResumeFocusUserOnly, chat.ControlKindCheckbox{}, d.searchEnabled())
	form.DeclareWithEnabled(ResumeFocusSort, chat.ControlKindButton{}, d.sortEnabled())
	form.DeclareWithEnabled(
		ResumeFocusSessions,
		chat.ControlKindChoiceList{Len: len(rows), Identity: chat.ListIdentity(identity), Selected: d.rowIndex},
		len(rows) > 0,
	)
	hitCount := 0
	if _, hits, ok := d.previewBody(rows); ok {
		hitCount = len(hits)
	}
	form.DeclareWithEnabled(
		ResumeFocusPreviousHit,
		chat.ControlKindButton{},
		d.previewHit > 0 && hitCount > 0,
	)
	form.DeclareWithEnabled(
		ResumeFocusNextHit,
		chat.ControlKindButton{},
		d.previewHit+1 < hitCount,
	)
	form.DeclareWithEnabled(ResumeFocusCancel, chat.ControlKindButton{}, true)
	if d.tab == ResumeTabHel {
		form.DeclareWithEnabled(ResumeFocusDestroy, chat.ControlKindButton{}, d.canDestroy(rows))
	}
	form.DeclareWithEnabled(ResumeFocusOpen, chat.ControlKindButton{}, d.canOpen(rows))
	form.EndFrame(ResumeFocusSessions)
}

// searchCaretAtEdge reports whether an arrow key pressed in the search box
// has no caret movement left to make, so it belongs to the tab strip
// instead. An empty box sits at both ends at once.
func (d *ResumeDialog) searchCaretAtEdge(code rune) bool {
	switch code {
	case tea.KeyLeft:
		return d.search.Cursor() == 0
	case tea.KeyRight:
		return d.search.Cursor() == len(d.search.Value())
	}
	return false
}

// searchEnabled: searches can use already indexed sessions while a build is
// running. Only an incompatible index prevents searching the history tabs.
func (d *ResumeDialog) searchEnabled() bool {
	if d.tab == ResumeTabLive {
		return true
	}
	status, ok := wikiSearchStateStatus(d.wikiSearch)
	return !ok || status.State != client.WikiIndexStateVersionMismatch
}

func (d *ResumeDialog) sortEnabled() bool {
	return d.searchEnabled() && !d.search.IsEmpty()
}

func (d *ResumeDialog) sortLabel() string {
	if d.mostRecent {
		return l10n.T("Sort: Most recent")
	}
	return l10n.T("Sort: Best match")
}

// searchPlaceholder is what stands in the search box while it cannot be
// typed into.
func (d *ResumeDialog) searchPlaceholder() (string, bool) {
	if d.tab == ResumeTabLive {
		return "", false
	}
	status, ok := wikiSearchStateStatus(d.wikiSearch)
	if ok && status.State == client.WikiIndexStateVersionMismatch {
		return l10n.T("History index is from a newer version"), true
	}
	return "", false
}

func (d *ResumeDialog) canOpen(rows []ResumeRow) bool {
	if d.rowIndex >= len(rows) {
		return false
	}
	row := &rows[d.rowIndex]
	_, unresumable := row.status.explanation()
	return d.tab.includes(row) && !unresumable && row.unavailableReason == nil
}

// canDestroy: only rows with a Mjolnir session record can be destroyed.
func (d *ResumeDialog) canDestroy(rows []ResumeRow) bool {
	if d.tab != ResumeTabHel || d.rowIndex >= len(rows) {
		return false
	}
	row := &rows[d.rowIndex]
	_, ok := row.sessionID()
	return d.tab.includes(row) && ok
}

func (d *ResumeDialog) isScanning() bool {
	for index := range d.profiles {
		switch d.profiles[index].scanState().(type) {
		case ImportScanPending, ImportScanRunning:
			return true
		default:
		}
	}
	return false
}

// scanProgress is the scanned and total counts across running and completed
// profiles.
func (d *ResumeDialog) scanProgress() (scanned int, total int) {
	for index := range d.profiles {
		switch scan := d.profiles[index].scanState().(type) {
		case ImportScanRunning:
			scanned += scan.Scanned
			total += scan.Total
		case ImportScanDone:
			scanned += scan.Total
			total += scan.Total
		case ImportScanPending, ImportScanFailed:
		}
	}
	return scanned, total
}

// previewWikiID is the history index session the preview pane is showing,
// which is the one behind the selected row. False when the row has none, and
// the pane is then not drawn at all.
func (d *ResumeDialog) previewWikiID(rows []ResumeRow) (string, bool) {
	index, ok := selectedIndex(d, len(rows))
	if !ok {
		return "", false
	}
	return rows[index].wikiID()
}

// hasPreview reports whether the dialog has a preview pane this frame.
func (d *ResumeDialog) hasPreview(rows []ResumeRow) bool {
	_, ok := d.previewWikiID(rows)
	return ok
}

// activeQuery is the query the pane is previewing passages for, or false
// when there is nothing typed and the pane shows the briefing instead.
func (d *ResumeDialog) activeQuery() (string, bool) {
	query := d.search.String()
	if strings.TrimSpace(query) == "" {
		return "", false
	}
	return query, true
}

// previewBody is the preview body as logical lines of spans, before
// wrapping, together with the logical line each hit starts on so the pane
// can be opened on a hit before the lines are wrapped.
//
// The body is the query's matching passages while a query is active, and
// the cached briefing otherwise, or one line saying it is on its way. Spans
// rather than a string because a hit preview highlights the matched words
// inside a line. ok is false when the selected row has no preview.
func (d *ResumeDialog) previewBody(rows []ResumeRow) (lines []chat.Line, hitLines []int, ok bool) {
	wikiID, ok := d.previewWikiID(rows)
	if !ok {
		return nil, nil, false
	}
	muted := chat.Style{}.Foreground(chat.ThemePalette().Muted)
	query, ok := d.activeQuery()
	if !ok {
		brief, ok := d.previews[wikiID]
		if !ok {
			return []chat.Line{chat.StyledLine(l10n.T("Loading the archived transcript…"), muted)}, nil, true
		}
		// The briefing's first line is the SessionWiki crate's own
		// `# Previous session: <title>` heading, which repeats the title of
		// the row the pane sits under.
		zone := displayNow().Location()
		for index, line := range resumeStrLines(brief) {
			if index == 0 {
				continue
			}
			lines = append(lines, chat.RawLine(localizeBriefDate(line, zone)))
		}
		return lines, nil, true
	}
	transcript, ok := d.hits[PreviewKey{WikiID: wikiID, Query: query, UserOnly: d.userOnly}]
	if !ok {
		return []chat.Line{chat.StyledLine(l10n.T("Loading the matching passages…"), muted)}, nil, true
	}
	lines, hitLines = hitTranscriptLines(&transcript)
	return lines, hitLines, true
}

func (d *ResumeDialog) scanFailures(width int) []chat.Line {
	if d.tab != ResumeTabImport {
		return nil
	}
	var lines []chat.Line
	for index := range d.profiles {
		profile := &d.profiles[index]
		if failed, ok := profile.scanState().(ImportScanFailed); ok {
			message := l10n.F("Scan failed for %s", fmt.Sprintf("%s: %s", profile.ProfileID, failed.Message))
			lines = append(lines, dialogsMessageLines(message, dialogsWarningStyle())...)
		}
	}
	return chat.WrapLines(lines, width)
}

// localizeBriefDate is the briefing's metadata line with its date moved to
// zone. The history index writes `- Tool: … | Date: YYYY-MM-DD HH:MM` in UTC,
// while every other time on screen is local. Any other line comes back unchanged.
func localizeBriefDate(line string, zone *time.Location) string {
	const marker = " | Date: "
	const format = "2006-01-02 15:04"
	if !strings.HasPrefix(line, "- Tool: ") {
		return line
	}
	at := strings.LastIndex(line, marker)
	if at < 0 {
		return line
	}
	start := at + len(marker)
	// Rust's `str::get(start..start + 16)`: in range and on character
	// boundaries.
	if start+16 > len(line) || (start+16 < len(line) && !utf8.RuneStart(line[start+16])) {
		return line
	}
	utc, err := time.ParseInLocation(format, line[start:start+16], time.UTC)
	if err != nil {
		return line
	}
	return line[:start] + utc.In(zone).Format(format) + line[start+16:]
}

// selectedIndex is the row the dialog points at, clamped to the list it
// actually has. A state reload can shrink the list under a selection that
// was valid a moment ago.
func selectedIndex(dialog *ResumeDialog, length int) (int, bool) {
	if length == 0 {
		return 0, false
	}
	return min(dialog.rowIndex, length-1), true
}

// tabStep is how far along the tab strip one arrow key moves, counted
// forward so the caller's % wraps Left around the left end of the strip.
func tabStep(code rune) (int, bool) {
	switch code {
	case tea.KeyLeft:
		return resumeTabCount - 1, true
	case tea.KeyRight:
		return 1, true
	}
	return 0, false
}

// timestampMs is epoch milliseconds for an RFC 3339 timestamp, or false
// when it cannot be parsed. An unparseable timestamp must not silently sort
// as "now".
func timestampMs(timestamp string) (int64, bool) {
	parsed, ok := core.ParseChronoRFC3339(timestamp)
	if !ok {
		return 0, false
	}
	return parsed.UnixMilli(), true
}

// helRow is the Mjolnir tab's row for one session.
func helRow(candidate client.ResumeCandidate) ResumeRow {
	status := helRowStatus(candidate.State)
	var details string
	if reason, ok := status.explanation(); ok {
		details = fmt.Sprintf("%s · %s", reason, candidate.Project)
	} else if !candidate.HasCheckpoint {
		details = l10n.F("no checkpoint · %s", candidate.Project)
	} else {
		details = candidate.Project
	}
	if candidate.Publication != nil {
		switch *candidate.Publication {
		case core.PublicationStateUnpublished:
			details += " · " + l10n.T("Unpublished work in recovery copy")
		case core.PublicationStateUnknown:
			details += " · " + l10n.T("Publication status unknown")
		default:
		}
	}
	var lastActivityMs int64
	if candidate.LastActivityMs != nil {
		lastActivityMs = *candidate.LastActivityMs
	}
	return ResumeRow{
		key:            resumeRowKeyHel(candidate.SessionID),
		profileID:      candidate.LastProfile,
		title:          candidate.Title,
		origin:         candidate.Origin,
		details:        details,
		lastActivityMs: lastActivityMs,
		status:         status,
		publication:    candidate.Publication,
	}
}

func helRowStatus(state core.SessionState) ResumeRowStatus {
	switch state {
	case core.SessionStateLost:
		return ResumeRowStatusLost
	case core.SessionStateDestroyedWithDataLoss:
		return ResumeRowStatusDataLoss
	default:
		return ResumeRowStatusResumable
	}
}

// unresumableReason is why a stopped record cannot be resumed at all, for
// the Sessions row that lists a stopped failure as well as for the dialog.
func unresumableReason(state core.SessionState) (string, bool) {
	return helRowStatus(state).explanation()
}

func unresumableNotice(reason string) string {
	return l10n.F("This session was %s. Use Destroy to remove its record.", reason)
}

// displayZone is the zone resume times display in: local time, except UTC
// under test so goldens do not follow the machine's time zone. It stands for
// Rust's `DisplayZone` type (chrono::Local, or chrono::Utc under cfg(test)).
// testing.Testing is true in any Go test binary, where Rust's cfg(test)
// covered only mj-tui's own tests.
func displayZone() *time.Location {
	if testing.Testing() {
		return time.UTC
	}
	return time.Local
}

func displayNow() time.Time {
	return time.Now().In(displayZone())
}

const sevenDaysMs int64 = 7 * 24 * 60 * 60 * 1_000

func formatLastActive(now time.Time, thenMs int64) string {
	if thenMs <= 0 {
		return l10n.Tc("last active time", "unknown")
	}
	// chrono's from_timestamp_millis covers years -262143 to 262142; past
	// that the instant is unknown, as it is in Rust.
	if thenMs > maxChronoTimestampMs {
		return l10n.Tc("last active time", "unknown")
	}
	then := time.UnixMilli(thenMs)
	nowMs := now.UnixMilli()
	elapsedMs := int64(0)
	if thenMs <= nowMs {
		elapsedMs = nowMs - thenMs
	}
	if elapsedMs > sevenDaysMs {
		return core.FormatDisplayTime(then.In(now.Location()), "Jan 2, 2006")
	}

	seconds := elapsedMs / 1_000
	switch {
	case seconds < 60:
		return l10n.T("just now")
	case seconds < 3_600:
		return minutesAgo(seconds / 60)
	case seconds < 86_400:
		return hoursAgo(seconds / 3_600)
	default:
		return daysAgo(seconds / 86_400)
	}
}

func minutesAgo(minutes int64) string {
	return l10n.Count(minutes, "%d minute ago", "%d minutes ago", minutes)
}

func hoursAgo(hours int64) string {
	return l10n.Count(hours, "%d hour ago", "%d hours ago", hours)
}

func daysAgo(days int64) string {
	return l10n.Count(days, "%d day ago", "%d days ago", days)
}

// lastActiveCells is the width the last-active column wants: its heading or
// the widest time formatLastActive writes, in the language on screen. A date
// past a week ("Sep 30, 2026") is never the widest.
func lastActiveCells() int {
	widest := 0
	for _, text := range []string{
		l10n.T("LAST ACTIVE"),
		l10n.Tc("last active time", "unknown"),
		l10n.T("just now"),
		minutesAgo(59),
		hoursAgo(23),
		daysAgo(sevenDaysMs / 86_400_000),
	} {
		widest = max(widest, chat.RawLine(text).Width())
	}
	return widest
}

// mergedResumeRows merges Hel's non-live records with the scanned native
// sessions. Without a query it returns every row newest first; with a history
// query it returns only the daemon's page, in the daemon's order.
//
// Dedupe rule: a Hel record whose native_session_id matches a scanned native
// session of the same harness replaces that native row entirely.
func mergedResumeRows(config *core.Config, state *core.StateState, history HistoryLoad, profiles []ImportProfileOption, wiki []client.WikiRow, tab ResumeTab, searching, indexedTime bool) []ResumeRow {
	// Until the daemon answers, nothing says which stopped sessions exist or
	// which native sessions Mjolnir already holds, so the Mjolnir and Import
	// rows wait for it. Archived search hits do not.
	var loaded *ResumeHistory
	if answer, ok := history.(HistoryLoadLoaded); ok {
		loaded = answer.Value
	}
	adopted := map[core.NativeIdentity]struct{}{}
	var ownCheckouts []string
	if loaded != nil {
		for key := range loaded.adopted {
			adopted[key] = struct{}{}
		}
		ownCheckouts = append(ownCheckouts, loaded.localCheckoutRoots...)
	}
	// Live records joined after the dialog opened can adopt more.
	for session := range state.Sessions.Values() {
		// Every record adopts its native session, live ones included: the
		// native file of a session Hel is running now must not be offered as
		// a second import.
		if session.NativeSessionID != nil {
			adopted[core.NativeIdentityKey(session.HarnessKind, *session.NativeSessionID)] = struct{}{}
		}
		// The record names one native thread, but a `/clear` starts another
		// and the store records it only at the next checkpoint. Every thread
		// that ran in the session's own checkout is the session's (R10-3).
		if checkout, err := state.Checkout(session.ID); err == nil {
			if managed, ok := checkout.(core.CheckoutManagedWorktree); ok && managed.Worktree != nil {
				if _, local := managed.Worktree.Target.(core.ManagedWorktreeTargetLocal); local {
					ownCheckouts = append(ownCheckouts, managed.Worktree.WorktreeRoot)
				}
			}
		}
	}
	var rows []ResumeRow
	var ordered []ResumeRow
	if loaded == nil {
		profiles = nil
	}
	// The daemon's rows, plus inactive records the feed itself carries (a
	// session that failed after the dialog opened). The feed's record is
	// newer when there is one: a session resumed since the dialog opened is
	// active now, and the Live tab lists it. A sub-agent is resumed through
	// its parent.
	if loaded != nil {
		ids := make([]string, 0, len(loaded.candidates))
		for id := range loaded.candidates {
			ids = append(ids, id)
		}
		slices.Sort(ids)
		for _, id := range ids {
			candidate := loaded.candidates[id]
			if state.Sessions.ContainsKey(candidate.SessionID) {
				continue
			}
			rows = append(rows, helRow(candidate))
		}
	}
	for session := range state.Sessions.Values() {
		if session.State.IsActive() || state.IsSubagentSession(session.ID) {
			continue
		}
		rows = append(rows, helRow(client.ResumeCandidateOf(session, config)))
	}
	// The suspended picker includes records absent from the live feed.
	// Compare all of its Mjolnir titles before search filters the rows.
	if tab == ResumeTabHel && len(rows) > 1 {
		var names chat.SessionNames
		for _, row := range rows {
			names.AddSuspended(row.key.ID, row.title)
		}
		for i, row := range rows {
			rows[i].titleSuffix = names.SuspendedSuffix(row.key.ID, row.title)
		}
	}
	for _, profile := range profiles {
		for _, native := range profile.Sessions {
			key := core.NativeIdentityKey(profile.HarnessKind, native.NativeSessionID)
			if _, held := adopted[key]; held {
				continue
			}
			if slices.ContainsFunc(ownCheckouts, func(checkout string) bool {
				return resumePathStartsWith(native.Cwd, checkout)
			}) {
				continue
			}
			rows = append(rows, ResumeRow{
				key:               resumeRowKeyNative(profile.HarnessKind, native.NativeSessionID),
				profileID:         profile.ProfileID,
				title:             native.Title,
				origin:            nativeProjectTarget(native.ProjectDirectory),
				details:           native.Details,
				lastActivityMs:    native.LastActivityMs,
				status:            ResumeRowStatusImportable,
				nativelyArchived:  native.NativelyArchived,
				unavailableReason: native.UnavailableReason,
				missingGitRepo:    native.MissingGitRepo,
			})
		}
	}
	// History index rows either annotate a row already here or become archived
	// rows of their own. Outside a search, an archived row is added only when
	// no Mjolnir record or importable native row already holds the session.
	// The first row of each Mjolnir session and of each native session, so a
	// hit finds its row without scanning the list.
	helIndices := map[string]int{}
	nativeIndices := map[core.NativeIdentity]int{}
	if len(wiki) > 0 {
		for index := range rows {
			switch key := rows[index].key; key.Kind {
			case ResumeRowKeyKindHel:
				if _, seen := helIndices[key.ID]; !seen {
					helIndices[key.ID] = index
				}
			case ResumeRowKeyKindNative:
				identity := core.NativeIdentityKey(key.Harness, key.ID)
				if _, seen := nativeIndices[identity]; !seen {
					nativeIndices[identity] = index
				}
			default:
			}
		}
	}
	// joined is the rows a hit already joined: a second index copy of the
	// same session joins the same row and must not list it again. The
	// daemon's order puts the better copy first, so the first one wins.
	joined := map[int]struct{}{}
	for index := range wiki {
		hit := &wiki[index]
		existing := -1
		// Archived search rows always stand on their own. Joining one to a
		// native scan row would move it off the tab whose SQL page it answers.
		if !searching || tab != ResumeTabArchive {
			native := -1
			if hit.NativeID != nil {
				if harness, nativeID, ok := nativeparser.ResolveWikiNative(hit.Tool, "", hit.NativeID, hit.Harness); ok {
					if index, found := nativeIndices[core.NativeIdentityKey(harness, nativeID)]; found {
						native = index
					}
				}
			}
			if hit.HelSessionID != nil {
				if index, found := helIndices[*hit.HelSessionID]; found {
					existing = index
				}
			}
			if existing < 0 {
				existing = native
			}
		}
		if existing >= 0 {
			if _, seen := joined[existing]; seen {
				continue
			}
			joined[existing] = struct{}{}
			row := &rows[existing]
			id := hit.ID
			row.wikiMatch = &id
			if indexedTime {
				lastActive := hit.Ended
				if lastActive == nil {
					lastActive = hit.Started
				}
				row.lastActivityMs = 0
				if lastActive != nil {
					if at, ok := timestampMs(*lastActive); ok {
						row.lastActivityMs = at
					}
				}
			}
			if snippet, ok := snippetText(hit); ok {
				row.details = fmt.Sprintf("%s · %s", row.details, snippet)
			}
			if searching {
				ordered = append(ordered, *row)
			}
			continue
		}
		if !hit.Archived || (searching && tab != ResumeTabArchive) {
			// An Import hit whose native file this machine's client-side scan
			// did not find has no row to join (import_dashboard.go's scan is
			// the source of import actions). SQL can return that hit, but the
			// TUI cannot render an actionable Import row for it.
			continue
		}
		// The index carries the profile for a Mjolnir row. Every other row
		// has only the tool that wrote it.
		profileID := hit.Tool
		if hit.Profile != nil {
			profileID = *hit.Profile
		}
		title := hit.Title
		if strings.TrimSpace(hit.Title) == "" {
			title = hit.ID
		}
		var lastActivityMs int64
		lastActive := hit.Ended
		if lastActive == nil {
			lastActive = hit.Started
		}
		if lastActive != nil {
			if ended, ok := timestampMs(*lastActive); ok {
				lastActivityMs = ended
			}
		}
		id := hit.ID
		row := ResumeRow{
			key:            resumeRowKeyArchive(hit.ID),
			profileID:      profileID,
			title:          title,
			origin:         archiveOriginOf(config, hit),
			details:        archiveDetails(hit),
			lastActivityMs: lastActivityMs,
			status:         ResumeRowStatusRestorable,
			wikiMatch:      &id,
			wikiProfile:    hit.Profile,
			wikiTarget:     hit.Target,
		}
		if searching {
			ordered = append(ordered, row)
		} else {
			rows = append(rows, row)
		}
	}
	if searching {
		return ordered
	}
	// Newest first across the whole merged list; the key breaks ties so the
	// order is stable between incremental scan updates.
	sortResumeRowsNewestFirst(rows)
	return rows
}

// snippetText is the matching text a search returned, on one line and
// without the markers the history index wraps a hit in.
func snippetText(hit *client.WikiRow) (string, bool) {
	if hit.Snippet == nil {
		return "", false
	}
	text := strings.NewReplacer("\n", " ", "\r", " ", "\u0002", "", "\u0003", "").Replace(*hit.Snippet)
	text = strings.Join(strings.Fields(text), " ")
	if text == "" {
		return "", false
	}
	return text, true
}

// archiveOriginOf is where an archived session ran, in the same shape the
// other tabs use.
//
// The index carries the real target for a Mjolnir session, so the row can
// name it the way the live session summary does. Without one there is
// nothing to go on but the project path, which is shown as a local origin.
func archiveOriginOf(config *core.Config, hit *client.WikiRow) string {
	project := sourceProjectPath(hit.Project)
	if hit.Target == nil {
		return archiveOrigin(project)
	}
	var projectPath *string
	if strings.TrimSpace(hit.Project) != "" {
		projectPath = &project
	}
	return core.TargetLabel(config, *hit.Target, projectPath)
}

// sourceProjectPath is the project a recorded directory stands for. A
// managed worktree lives at `<repository>/.mj/worktrees/<session id>/<relative>`;
// the project it works on is `<repository>/<relative>`, which is what the
// other tabs name.
func sourceProjectPath(path string) string {
	parts := resumePathComponents(path)
	marker := -1
	for index := 0; index+3 <= len(parts); index++ {
		if parts[index] == ".mj" && parts[index+1] == "worktrees" {
			marker = index
			break
		}
	}
	if marker < 0 {
		return path
	}
	return resumeJoinComponents(append(slices.Clone(parts[:marker]), parts[marker+3:]...))
}

func archiveOrigin(project string) string {
	name, ok := resumePathFileName(project)
	if !ok {
		return localOrigin
	}
	return localOrigin + "/" + name
}

func archiveDetails(hit *client.WikiRow) string {
	// The English says "messages" whatever the count; a translation agrees
	// with it.
	details := l10n.Count(hit.Msgs, "archived · %d message", "archived · %d messages", hit.Msgs)
	if snippet, ok := snippetText(hit); ok {
		details += " · " + snippet
	} else if hit.Preview != nil && strings.TrimSpace(*hit.Preview) != "" {
		details += " · " + strings.TrimSpace(*hit.Preview)
	}
	return details
}

// buildResumeRows is the rows one history tab shows: the merged sources split
// by ownership, with checkpoint sizes appended and the open tab's hit count.
//
// The dialog has two search paths, and this is the index's. With an empty
// query a tab lists everything it owns, newest first. With a query it lists
// only the rows the index returned, in index rank order for best match or
// activity order for most recent. The Live tab uses the same build's session
// snapshot, so metadata matches and conversation matches are not restricted
// to the history page.
func buildResumeRows(config *core.Config, state *core.StateState, dialog *resumeRowsQuery, checkpointArchiveSizes map[string]*uint64) ([]ResumeRow, [resumeTabCount]int) {
	searching := dialog.search != ""
	merged := mergedResumeRows(config, state, dialog.history, dialog.profiles, dialog.wiki, dialog.tab, searching, searching && dialog.inputs.mostRecent)
	var hits [resumeTabCount]int
	var rows []ResumeRow
	for _, row := range merged {
		if !dialog.tab.includes(&row) {
			continue
		}
		// The checkpoint's size is loaded in the background, so it is
		// appended here rather than folded into the pure merge. Only a
		// settled record is described by its checkpoint; on a running
		// session the size belongs to whatever it was resumed from.
		if row.key.Kind == ResumeRowKeyKindHel {
			if size, ok := checkpointArchiveSizes[row.key.ID]; ok && size != nil {
				row.details += fmt.Sprintf(" · %s", formatResourceBytes(*size))
			}
		}
		if id, ok := row.sessionID(); ok {
			if record := state.Sessions.GetShared(id); record != nil && record.LastError != nil {
				row.details += " · " + *record.LastError
			}
		}
		rows = append(rows, row)
	}
	if searching {
		hits[dialog.tab.index()] = len(rows)
	}
	return rows, hits
}

// resumeRowsInputs is what a build's answer is checked against: the dialog's
// open time, native profile scan, query, sort mode, tab and state
// filter. An answer applies whenever it answers these, whatever the feeds did
// meanwhile.
type resumeRowsInputs struct {
	profileScanID uint64
	openedAt      time.Time
	search        string
	userOnly      bool
	mostRecent    bool
	tab           ResumeTab
	liveState     *SessionStateFilter
}

func newResumeRowsInputs(dialog *ResumeDialog) resumeRowsInputs {
	return resumeRowsInputs{
		profileScanID: dialog.profileScanID,
		openedAt:      dialog.openedAt,
		search:        dialog.search.String(),
		userOnly:      dialog.userOnly,
		mostRecent:    dialog.mostRecent,
		tab:           dialog.tab,
		liveState:     dialog.liveState,
	}
}

func (a resumeRowsInputs) equal(b resumeRowsInputs) bool {
	return a.profileScanID == b.profileScanID && a.sameQuery(b)
}

func (a resumeRowsInputs) sameQuery(b resumeRowsInputs) bool {
	return a.openedAt.Equal(b.openedAt) && a.search == b.search && a.userOnly == b.userOnly &&
		a.mostRecent == b.mostRecent && a.tab == b.tab &&
		(a.liveState == nil) == (b.liveState == nil) &&
		(a.liveState == nil || *a.liveState == *b.liveState)
}

// rowsAnswerCurrent is whether the displayed rows answer the dialog's
// current inputs.
func (d *ResumeDialog) rowsAnswerCurrent() bool {
	return d.rowsQuery != nil && d.rowsQuery.equal(newResumeRowsInputs(d))
}

// resumeRowsQuery is the dialog's side of a build: what was typed, the tab,
// and the answers it holds. Every part is replaced rather than edited, so a
// build can read its copy while the dashboard goes on.
type resumeImportCache struct {
	revision, stateRevision uint64
	keys                    []client.WikiNativeKey
}

type resumeRowsQuery struct {
	importRevision uint64
	importCache    *resumeImportCache
	inputs         resumeRowsInputs
	search         string
	tab            ResumeTab
	liveState      *SessionStateFilter
	liveSearch     LiveSearchState
	history        HistoryLoad
	profiles       []ImportProfileOption
	wiki           []client.WikiRow
}

// newResumeRowsQuery is Rust's From<&ResumeDialog> for ResumeRowsQuery.
func newResumeRowsQuery(dialog *ResumeDialog) resumeRowsQuery {
	return resumeRowsQuery{
		importRevision: dialog.importRevision,
		importCache:    dialog.importCache,
		inputs:         newResumeRowsInputs(dialog),
		search:         dialog.search.String(),
		tab:            dialog.tab,
		liveState:      dialog.liveState,
		liveSearch:     dialog.liveSearch,
		history:        dialog.history,
		profiles:       dialog.profiles,
		wiki:           dialog.wiki,
	}
}

// ResumeRowsBuild holds the immutable inputs of one background build. It is
// cheap to take: every input is a persistent map or a value the dashboard
// replaces instead of editing.
type ResumeRowsBuild struct {
	stateRevision uint64
	generation    uint64
	config        core.Config
	state         core.StateState
	dialog        resumeRowsQuery
	sizes         core.SharedSnapshot[map[string]*uint64]
	operations    core.SnapshotMap[string, SessionOperationDisplay]
	moves         core.SnapshotMap[string, core.MoveOperation]
	verdicts      core.SnapshotMap[string, wiretypes.SessionVerdict]
	stopped       core.SnapshotMap[string, client.SessionRecordWithVerdict]
	sources       core.SnapshotMap[string, core.ProjectSourceIdentity]
	attention     map[string]AttentionLevel
	activity      map[string]uint64
	workspaces    map[string]string
}

// ResumeRowsAnswer is what a build computed from its inputs.
type ResumeRowsAnswer struct {
	importable *resumeImportCache
	inputs     resumeRowsInputs
	rows       []ResumeRow
	identity   string
	hits       [resumeTabCount]int
}

func (b *ResumeRowsBuild) transition(id string) *core.SessionTransitionKind {
	return sessionTransition(b.verdict(id), b.operations.GetShared(id))
}

func (b *ResumeRowsBuild) verdict(id string) wiretypes.SessionVerdict {
	return sessionVerdict(id, b.verdicts, b.stopped)
}

func (b *ResumeRowsBuild) liveRows() []ResumeRow {
	dialog := &b.dialog
	query := strings.ToLower(strings.TrimSpace(dialog.search))
	var rows []ResumeRow
	for session := range b.state.Sessions.Values() {
		attention := func() AttentionLevel {
			if level, ok := b.attention[session.ID]; ok {
				return level
			}
			return AttentionLevelInactive
		}
		if !openableWorkspaceSession(
			session,
			b.state.IsSubagentSession(session.ID),
			b.verdict(session.ID),
			b.transition(session.ID),
			attention,
		) || (dialog.liveState != nil && !dialog.liveState.admits(attention())) {
			continue
		}
		if query != "" {
			source := sessionProjectSource(session, &b.state, &b.config, b.sources)
			branch := sessionSearchBranch(session, &b.state)
			workspace, named := b.workspaces[session.WorkspaceID]
			if !named {
				workspace = session.WorkspaceID
			}
			// "User messages only" admits a session only for what its user
			// said, so its title, project, branch and workspace do not count.
			metadata := !dialog.inputs.userOnly &&
				(matchesSessionMetadata(session, source, branch, query) ||
					strings.Contains(strings.ToLower(workspace), query))
			if !metadata && !liveSearchStateMatches(dialog.liveSearch, session.ID) {
				continue
			}
		}
		origin, named := b.workspaces[session.WorkspaceID]
		if !named {
			origin = session.WorkspaceID
		}
		details := session.ProjectName(&b.config)
		publication, published := session.PublicationState()
		if published {
			details += " · " + l10n.T("Publication status unknown")
		}
		// The session record's `updated_at` changes only with the record, so
		// for a running session it is often the creation time. The
		// projection's last activity is what the Sessions pane orders by
		// (I1-16).
		var lastActivityMs int64
		if at, ok := b.activity[session.ID]; ok && at <= math.MaxInt64 {
			lastActivityMs = int64(at)
		} else if updated, ok := timestampMs(session.UpdatedAt); ok {
			lastActivityMs = updated
		}
		var publicationState *core.PublicationState
		if published {
			publicationState = &publication
		}
		var wikiMatch *string
		if liveSearchStateMatches(dialog.liveSearch, session.ID) {
			id := session.ID
			wikiMatch = &id
		}
		rows = append(rows, ResumeRow{
			key:            resumeRowKeyLive(session.ID),
			profileID:      session.LastProfile,
			title:          session.ListedTitle(),
			origin:         origin,
			details:        details,
			lastActivityMs: lastActivityMs,
			status:         ResumeRowStatusRunning,
			publication:    publicationState,
			wikiMatch:      wikiMatch,
		})
	}
	if dialog.search != "" && !dialog.inputs.mostRecent {
		// Conversation matches keep the index's rank. Metadata-only matches
		// follow them, newest first.
		slices.SortStableFunc(rows, func(left, right ResumeRow) int {
			leftRank, leftConversation := liveSearchStateRank(dialog.liveSearch, left.key.ID)
			rightRank, rightConversation := liveSearchStateRank(dialog.liveSearch, right.key.ID)
			if leftConversation != rightConversation {
				if leftConversation {
					return -1
				}
				return 1
			}
			if leftConversation {
				if order := cmp.Compare(leftRank, rightRank); order != 0 {
					return order
				}
				return left.key.compare(right.key)
			}
			return compareResumeRowsNewestFirst(left, right)
		})
	} else {
		sortResumeRowsNewestFirst(rows)
	}
	return rows
}

// Build computes one answer entirely from the captured inputs.
func (b *ResumeRowsBuild) Build() ResumeRowsAnswer {
	dialog := &b.dialog
	var historyRows []ResumeRow
	hits := [resumeTabCount]int{}
	// The Live tab has its own search and shows none of the history rows.
	if dialog.tab != ResumeTabLive || dialog.search == "" {
		historyRows, hits = buildResumeRows(&b.config, &b.state, dialog, *b.sizes.Get())
	}
	var live []ResumeRow
	if dialog.tab == ResumeTabLive || dialog.search != "" {
		live = b.liveRows()
	}
	if dialog.search != "" {
		// The Live count is the Live list's own length: metadata and
		// conversation matches, or conversation matches alone with
		// "User messages only".
		hits[ResumeTabLive.index()] = len(live)
	}
	rows := historyRows
	if dialog.tab == ResumeTabLive {
		rows = live
	}
	rows = slices.DeleteFunc(rows, func(row ResumeRow) bool {
		id, ok := row.sessionID()
		return ok && b.transition(id) != nil
	})
	for index := range rows {
		row := &rows[index]
		// Recovery is the settled record's offer; Enter on a running session
		// goes to it, so a mark inviting a recovery here would not act.
		var operation *core.MoveOperation
		switch row.key.Kind {
		case ResumeRowKeyKindHel:
			if loaded, ok := dialog.history.(HistoryLoadLoaded); ok {
				if retained, ok := loaded.Value.moves[row.key.ID]; ok {
					operation = &retained
				} else if retained, ok := b.moves.Get(row.key.ID); ok {
					operation = &retained
				}
			}
		case ResumeRowKeyKindLive:
			if session := b.state.Sessions.GetShared(row.key.ID); session != nil && !session.State.IsActive() {
				if retained, ok := b.moves.Get(row.key.ID); ok {
					operation = &retained
				}
			}
		default:
		}
		if id, ok := row.sessionID(); ok {
			verdict := b.verdict(id)
			if dialog.tab == ResumeTabHel {
				if verdict.RecoveryHold() == core.RecoveryHoldCommittedUpgrade && verdict.ContainerUpgradeRetry.Offered() {
					row.retryUpgrade = true
				} else if refusal := recoveryRefusal(id, verdict); refusal != "" {
					row.unavailableReason = &refusal
				}
			}
			if verdict.MoveRetry {
				row.moveRecovery = operation
			}
		}
	}
	// The list control's identity is computed here, off the loop, and shared
	// with the control, so a keystroke does not format every row key.
	keys := make([]string, len(rows))
	for index := range rows {
		keys[index] = rows[index].key.GoString()
	}
	identity := "[" + strings.Join(keys, ", ") + "]"
	membership := dialog.importCache
	if membership == nil || membership.revision != dialog.importRevision || membership.stateRevision != b.stateRevision {
		membership = &resumeImportCache{revision: dialog.importRevision, stateRevision: b.stateRevision}
		all := mergedResumeRows(&b.config, &b.state, dialog.history, dialog.profiles, nil, ResumeTabImport, false, false)
		seen := map[client.WikiNativeKey]struct{}{}
		for _, row := range all {
			if row.key.Kind != ResumeRowKeyKindNative {
				continue
			}
			identity := core.NativeIdentityKey(row.key.Harness, row.key.ID)
			key := client.WikiNativeKey{Harness: identity.Harness, NativeID: identity.NativeSessionID}
			if _, exists := seen[key]; exists {
				continue
			}
			seen[key] = struct{}{}
			membership.keys = append(membership.keys, key)
		}
	}

	return ResumeRowsAnswer{inputs: b.dialog.inputs, rows: rows, identity: identity, hits: hits, importable: membership}
}

// RebuildResumeRows marks the current derived answer obsolete. Every
// mutation of the inputs the rows derive from calls this. A single pending
// build absorbs a burst of them: a build runs off the dashboard loop from a
// snapshot of the inputs, and its answer replaces the rows when it is still
// the newest. Moving the selection only reads the rows.
func (d *DashboardState) RebuildResumeRows() {
	d.resumeBuildGeneration++
	d.resumeBuildDirty = resumeDialog(d.mode) != nil
	if !d.resumeBuildDirty && len(d.resumeRowsField) > 0 {
		old := d.resumeRowsField
		d.resumeRowsField = nil
		retire(old)
	}
	if !d.resumeBuildDirty {
		d.resumeHitCounts = make([]int, resumeTabCount)
	}
	if d.resumeBuildAuto {
		d.finishResumeRowsForTest()
	}
}

// TakeResumeRowsBuild captures the newest inputs, only when no other build is
// outstanding. nil when nothing needs building.
func (d *DashboardState) TakeResumeRowsBuild() *ResumeRowsBuild {
	// A change to the derived session facts (attention, activity, the listed
	// set) has no invalidation hook of its own; a build that read other
	// revisions than the facts have now is stale.
	if resumeDialog(d.mode) != nil && d.resumeFactsInputs != nil &&
		*d.resumeFactsInputs != d.sessionFactsInputs() && !d.resumeBuildDirty {
		d.RebuildResumeRows()
	}
	if !d.resumeBuildDirty || d.resumeBuildInFlight != nil {
		return nil
	}
	dialog := resumeDialog(d.mode)
	if dialog == nil {
		return nil
	}
	attention, activity := d.sessionFacts().resumeFacts()
	factsInputs := d.sessionFactsInputs()
	d.resumeFactsInputs = &factsInputs
	build := &ResumeRowsBuild{
		generation:    d.resumeBuildGeneration,
		stateRevision: d.state.Revision(),
		config:        *d.config.Get(),
		state:         *d.state.Get(),
		dialog:        newResumeRowsQuery(dialog),
		sizes:         d.checkpointArchiveSizes,
		operations:    *d.sessionOperations.Get(),
		moves:         d.moveOperations,
		verdicts:      *d.sessionVerdicts.Get(),
		stopped:       d.stoppedRecords,
		sources:       *d.projectSources.Get(),
		attention:     attention,
		activity:      activity,
		workspaces:    maps.Clone(d.workspaceNames),
	}
	d.resumeBuildDirty = false
	generation := build.generation
	d.resumeBuildInFlight = &generation
	return build
}

// ApplyResumeRowsBuild accepts an answer for the current query, even if feed
// data changed meanwhile: newer data only schedules the one follow-up
// build. It keeps the selected row by key. A failed build is reported as a
// notice.
func (d *DashboardState) ApplyResumeRowsBuild(generation uint64, answer ResumeRowsAnswer, err error) {
	if d.resumeBuildInFlight == nil || *d.resumeBuildInFlight != generation {
		if err == nil {
			retire(answer)
		}
		return
	}
	d.resumeBuildInFlight = nil
	switch {
	case err != nil:
		d.SetFailureNotice(l10n.F("Could not build session search: %s", err))
	case resumeDialog(d.mode) != nil && answer.inputs.equal(newResumeRowsInputs(resumeDialog(d.mode))):
		wasEmpty := len(d.resumeRowsField) == 0
		listHadFocus := false
		if dialog := resumeDialog(d.mode); dialog != nil {
			listHadFocus = dialog.form.IsFocused(ResumeFocusSessions)
		}
		retire(d.resumeRowsField)
		d.resumeRowsField = answer.rows
		if answer.importable != nil {
			if dialog := resumeDialogMut(&d.mode); dialog != nil && dialog.importRevision == answer.importable.revision && d.state.Revision() == answer.importable.stateRevision {
				dialog.importCache = answer.importable
				d.resumeImportable = answer.importable.keys
			}
		}
		d.resumeRowsIdentity = answer.identity
		d.resumeHitCounts = answer.hits[:]
		if dialog := resumeDialogMut(&d.mode); dialog != nil {
			// The first answer to a new query or tab opens on its best row,
			// as the synchronous rebuild did; a selection made on the
			// previous query's rows does not carry over.
			if dialog.rowsQuery == nil || !dialog.rowsQuery.sameQuery(answer.inputs) {
				dialog.selected = nil
				dialog.rowIndex = 0
			}
			inputs := answer.inputs
			dialog.rowsQuery = &inputs
		}
		d.resyncResumeSelection()
		if dialog := resumeDialogMut(&d.mode); dialog != nil {
			// An empty answer returns focus to the tab strip when the list
			// held it, rather than letting it fall to an action button.
			if len(d.resumeRowsField) == 0 && listHadFocus {
				dialog.form.Focus(ResumeFocusTabs)
			} else if wasEmpty && len(d.resumeRowsField) > 0 && dialog.focusListOnArrival {
				if focus, ok := dialog.form.Focused(); !ok || focus == ResumeFocusTabs {
					dialog.form.Focus(ResumeFocusSessions)
				}
			}
			if len(d.resumeRowsField) > 0 {
				dialog.focusListOnArrival = false
			}
		}
	default:
		retire(answer)
	}
}

// ResumeRowsBuildGeneration is the generation a build was taken at, which
// its answer is reported under.
func ResumeRowsBuildGeneration(build *ResumeRowsBuild) uint64 {
	return build.generation
}

// finishResumeRowsForTest runs a build at once, so a test sees the rows its
// last change asked for.
func (d *DashboardState) finishResumeRowsForTest() {
	if build := d.TakeResumeRowsBuild(); build != nil {
		d.ApplyResumeRowsBuild(build.generation, build.Build(), nil)
	}
}

// resumeRows are the rows the open dialog shows; empty when no dialog is
// open. lib.rs's field of the same name is resumeRowsField in Go.
func (d *DashboardState) resumeRows() []ResumeRow {
	return d.resumeRowsField
}

// NeedsFastTick reports whether anything on screen animates on its own and
// so needs a redraw faster than the one-second clock: loading dialogs,
// session activity, or an in-flight lifecycle transition.
func (d *DashboardState) NeedsFastTick() bool {
	dialogAnimates := false
	switch mode := d.mode.(type) {
	case ModeImporting:
		dialogAnimates = true
	case ModeTargetActions:
		dialogAnimates = mode.TargetActionsDialog != nil && mode.testing != nil
	case ModeResumeDialog:
		// The Import tab label carries a scan spinner whichever tab is on
		// screen.
		dialog := mode.ResumeDialog
		_, wikiPending := dialog.wikiSearch.(WikiSearchStatePending)
		_, wikiRefreshing := dialog.wikiSearch.(WikiSearchStateRefreshing)
		_, livePending := dialog.liveSearch.(LiveSearchStatePending)
		_, liveRefreshing := dialog.liveSearch.(LiveSearchStateRefreshing)
		_, historyLoading := dialog.history.(HistoryLoadLoading)
		dialogAnimates = dialog.isScanning() ||
			dialog.sync.Scanning() ||
			wikiPending || wikiRefreshing ||
			(dialog.tab == ResumeTabLive && (livePending || liveRefreshing)) ||
			historyLoading
	default:
	}
	if dialogAnimates {
		return true
	}
	if sync := d.sessionsText.Get().sync; sync != nil && sync.Scanning() {
		return true
	}
	if d.openingSession != nil {
		return true
	}
	operations := d.sessionOperations.Get()
	for _, session := range d.orderedSessions() {
		if operations.ContainsKey(session.ID) {
			return true
		}
		if session.LastError == nil {
			switch session.State {
			case core.SessionStateProvisioning, core.SessionStateCheckpointing,
				core.SessionStateClosing, core.SessionStateDestroying:
				return true
			default:
			}
		}
		if d.sessionIsWorking(session.ID) {
			return true
		}
	}
	return false
}

func (d *DashboardState) resumeCommandSessionID() (string, bool) {
	dialog := resumeDialog(d.mode)
	if dialog == nil || !dialog.rowsAnswerCurrent() {
		return "", false
	}
	rows := d.resumeRows()
	index, ok := selectedIndex(dialog, len(rows))
	if !ok {
		return "", false
	}
	return rows[index].sessionID()
}

func (d *DashboardState) ShowResumeDialog(discoveryID uint64, profiles []ImportProfileOption) {
	d.resumeImportable = nil
	d.wikiSearchGeneration++
	d.mode = ModeResumeDialog{&ResumeDialog{
		discoveryID:   discoveryID,
		profileScanID: discoveryID,
		sync:          SyncEpisode{ID: discoveryID},
		profiles:      profiles,
		// The sessions a person is most likely looking for are the ones
		// running now, so that is the tab the dialog opens on.
		tab:           ResumeTabLive,
		search:        chat.NewTextInput(),
		form:          chat.NewDialog[ResumeFocus](),
		openedAt:      time.Now(),
		wikiRequestID: d.wikiSearchGeneration,
		wikiSearch:    WikiSearchStatePending{},
		liveSearch:    LiveSearchStateAnswered{Value: map[string]int{}},
		previews:      map[string]string{},
		hits:          map[PreviewKey]client.WikiHitTranscript{},
		history:       HistoryLoadLoading{},

		focusListOnArrival: true,
	}}
	d.RebuildResumeRows()
	// Record which row the initial selection lands on, so the first
	// incremental scan result cannot slide the selection out from under it.
	d.resyncResumeSelection()
	// The dialog opens on Live with nothing focused yet, so the list gets the
	// default focus EndFrame hands out; `/` or a click moves it to the search
	// box from there.
}

// SetResumeFilter seeds Open with the workspace filter before its first
// background search.
func (d *DashboardState) SetResumeFilter(query string, state *SessionStateFilter) {
	if dialog := resumeDialogMut(&d.mode); dialog != nil {
		dialog.search = chat.TextInputFromValue(query)
		if state != nil {
			filter := *state
			dialog.liveState = &filter
		} else {
			dialog.liveState = nil
		}
	}
	d.RebuildResumeRows()
	d.resyncResumeSelection()
}

// SessionRecord is one session's record: the live one from the runtime feed,
// or else a stopped one loaded on demand for the resume dialog, `mj go`, or
// an import. The feed carries only live sessions.
func (d *DashboardState) SessionRecord(sessionID string) *core.SessionRecord {
	if session := d.state.Get().Sessions.GetShared(sessionID); session != nil {
		return session
	}
	if cached := d.stoppedRecords.GetShared(sessionID); cached != nil {
		return &cached.Record
	}
	return nil
}

// SetFailedLaunchRetries replaces what new-session defaults are chosen from.
func (d *DashboardState) SetFailedLaunchRetries(sessions map[string]struct{}) {
	d.failedLaunchRetries = sessions
}

func (d *DashboardState) SetContainerUpgradeSessions(sessions map[string]struct{}) {
	d.containerUpgradeSessions = sessions
}

func (d *DashboardState) SetRecentLaunch(recent *core.RecentLaunch) {
	d.recentLaunch = recent
}

func (d *DashboardState) SetLaunchRecency(recency []wiretypes.LaunchRecency) {
	d.launchRecency = recency
}

// ResumeCheckpointArchives is the checkpoint archives of the open dialog's
// Mjolnir rows, whose sizes the rows show.
func (d *DashboardState) ResumeCheckpointArchives() core.SnapshotMap[string, string] {
	archives := core.NewSnapshotMap[string, string]()
	dialog := resumeDialog(d.mode)
	if dialog == nil {
		return archives
	}
	loaded, ok := dialog.history.(HistoryLoadLoaded)
	if !ok {
		return archives
	}
	for _, candidate := range loaded.Value.candidates {
		if candidate.CheckpointArchive != nil {
			archives.Insert(candidate.SessionID, *candidate.CheckpointArchive)
		}
	}
	return archives
}

// RememberStoppedRecord keeps one stopped record that something loaded on
// demand: the session `mj go` starts in, or a session just imported.
func (d *DashboardState) RememberStoppedRecord(session client.SessionRecordWithVerdict) {
	session.Record.PublishedMirrorAtMs = session.Verdict.PublishedMirrorAtMs
	d.stoppedRecords.Insert(session.Record.ID, session)
}

// ApplyResumeRecord opens the resume wizard on a record fetched for the row
// picked in the open dialog. An answer for a dialog that has since closed,
// or for a row no longer being opened, is dropped. record is nil when the
// session no longer exists; err is set when it could not be loaded.
func (d *DashboardState) ApplyResumeRecord(sessionID string, record *client.SessionRecordWithVerdict, err error) DashboardAction {
	dialog := resumeDialog(d.mode)
	if dialog == nil || dialog.opening == nil || *dialog.opening != sessionID {
		return DashboardActionNone{}
	}
	dialog.opening = nil
	switch {
	case err != nil:
		d.notices.Set(l10n.F("Could not load the session to resume: %s", client.FailureText(err)))
		return DashboardActionNone{}
	case record == nil:
		d.notices.Set(l10n.T("That session no longer exists."))
		return DashboardActionNone{}
	}
	d.RememberStoppedRecord(*record)
	var action DashboardAction = DashboardActionNone{}
	d.inMode(isMode[ModeResumeDialog], func() {
		d.CancelModal()
		action = d.BeginResumeFor(sessionID)
	})
	return action
}

// ApplyResumeCandidates installs the daemon's answer about stopped sessions
// in the open dialog. Returns whether it was installed; an answer for a
// dialog that has since closed or reopened is dropped.
func (d *DashboardState) ApplyResumeCandidates(discoveryID uint64, candidates client.ResumeCandidates, err error) bool {
	dialog := resumeDialog(d.mode)
	if dialog == nil || dialog.discoveryID != discoveryID {
		return false
	}
	if err != nil {
		dialog.history = HistoryLoadFailed{Value: client.FailureText(err)}
	} else {
		history := resumeHistoryFrom(candidates)
		dialog.history = HistoryLoadLoaded{Value: &history}
	}
	dialog.importRevision++
	d.RebuildResumeRows()
	d.resyncResumeSelection()
	return true
}

// RefreshResumeProfiles starts a new native scan only when its sources
// change. History and sync still belong to the original discovery.
func (d *DashboardState) RefreshResumeProfiles(scanID uint64, previous core.Config) bool {
	dialog := resumeDialog(d.mode)
	if dialog == nil {
		return false
	}
	config := d.config.Get()
	profiles := ResumeScanProfiles(*config)
	if len(profiles) == len(dialog.profiles) && !slices.ContainsFunc(profiles, func(scan ImportProfileOption) bool {
		old, ok := previous.EnabledProfile(scan.ProfileID)
		return !ok || old.Kind != scan.HarnessKind || old.Home != config.Profiles[scan.ProfileID].Home
	}) {
		return false
	}
	dialog.profileScanID = scanID
	dialog.profiles = profiles
	dialog.importCache = nil
	dialog.importRevision++
	d.RebuildResumeRows()
	return true
}

// ApplyResumeProfile folds one profile's scan result into the open dialog,
// keeping the selection on the same row.
func (d *DashboardState) ApplyResumeProfile(discoveryID uint64, profile ImportProfileOption) {
	d.ApplyResumeProfiles(discoveryID, []ImportProfileOption{profile})
}

// ApplyResumeProfiles installs a batch from one discovery before rebuilding
// the derived list.
func (d *DashboardState) ApplyResumeProfiles(discoveryID uint64, updates []ImportProfileOption) {
	dialog := resumeDialog(d.mode)
	if dialog == nil || dialog.profileScanID != discoveryID {
		return
	}
	// The slice may be shared with a copy of the dialog, so it is replaced
	// rather than changed in place (Rust's Arc::make_mut).
	profiles := slices.Clone(dialog.profiles)
	changed := false
	membershipChanged := false
	for _, profile := range updates {
		index := slices.IndexFunc(profiles, func(candidate ImportProfileOption) bool {
			return candidate.ProfileID == profile.ProfileID
		})
		switch {
		case index >= 0 && importProfileOptionEqual(&profiles[index], &profile):
		case index >= 0:
			if !importProfileMembershipEqual(&profiles[index], &profile) {
				membershipChanged = true
			}
			profiles[index] = profile
			changed = true
		default:
			if len(profile.Sessions) > 0 {
				membershipChanged = true
			}
			profiles = append(profiles, profile)
			changed = true
		}
	}
	if !changed {
		return
	}
	dialog.profiles = profiles
	if membershipChanged {
		dialog.importRevision++
	}
	d.RebuildResumeRows()
	d.resyncResumeSelection()
}

// ResumeSearchRequestID: the query remains active while a temporary overlay
// covers its dialog.
func (d *DashboardState) ResumeSearchRequestID() (uint64, bool) {
	dialog := resumeDialog(d.mode)
	if dialog == nil {
		return 0, false
	}
	return dialog.wikiRequestID, true
}

func (d *DashboardState) ApplyWikiSearch(requestID uint64, page client.WikiSearchPage) {
	d.ApplyWikiSearchResult(requestID, page, nil)
}

// ApplyResumeTextSearchResult: both searches belong to the dialog's one
// query generation; a delayed answer can never put an older query's rows or
// previews into the list.
func (d *DashboardState) ApplyResumeTextSearchResult(requestID uint64, matches []client.SessionTextMatch, err error) bool {
	dialog := resumeDialogMut(&d.mode)
	if dialog == nil || dialog.wikiRequestID != requestID {
		return false
	}
	if err != nil {
		if _, refreshing := dialog.liveSearch.(LiveSearchStateRefreshing); refreshing {
			message := client.FailureText(err)
			dialog.sync.Status = &client.DaemonResult[client.WikiSyncStatus]{Err: &message}
		}
		dialog.liveSearch = LiveSearchStateFailed{Value: client.FailureText(err)}
	} else {
		found := make(map[string]int, len(matches))
		for rank, hit := range matches {
			if _, seen := found[hit.SessionID]; !seen {
				found[hit.SessionID] = rank
			}
		}
		dialog.liveSearch = LiveSearchStateAnswered{Value: found}
	}
	d.RebuildResumeRows()
	return true
}

// ApplyWikiSearchResult: successes and failures share one admission point,
// including refreshes.
func (d *DashboardState) ApplyWikiSearchResult(requestID uint64, page client.WikiSearchPage, err error) bool {
	dialog := resumeDialogMut(&d.mode)
	if dialog == nil || dialog.wikiRequestID != requestID {
		return false
	}
	if err != nil {
		if _, refreshing := dialog.wikiSearch.(WikiSearchStateRefreshing); refreshing {
			message := client.FailureText(err)
			dialog.sync.Status = &client.DaemonResult[client.WikiSyncStatus]{Err: &message}
		}
		dialog.wikiSearch = WikiSearchStateFailed{Value: client.FailureText(err)}
	} else {
		dialog.wikiSearch = WikiSearchStateAnswered{Value: page.Status}
		if !wikiRowsEqual(dialog.wiki, page.Rows) {
			dialog.wiki = page.Rows
		}
	}
	d.RebuildResumeRows()
	return true
}

// NextWikiPreview is the preview the open dialog still needs for the row
// under its selection: the query's matching passages while a query is
// active, and the briefing otherwise. DashboardActionNone when it has it
// already, or has asked for it.
//
// Moving the selection asks for one. A search answer can also put a
// different row under an unmoved selection, and that row's transcript is
// what the preview pane is already promising, so it is asked for here.
func (d *DashboardState) NextWikiPreview() DashboardAction {
	var wikiID string
	haveRow := false
	if row := d.selectedResumeRow(); row != nil {
		wikiID, haveRow = row.wikiID()
	}
	dialog := resumeDialogMut(&d.mode)
	if dialog == nil || !haveRow {
		return DashboardActionNone{}
	}
	query, ok := dialog.activeQuery()
	if !ok {
		if _, cached := dialog.previews[wikiID]; cached ||
			(dialog.previewPending != nil && *dialog.previewPending == wikiID) {
			return DashboardActionNone{}
		}
		pending := wikiID
		dialog.previewPending = &pending
		return DashboardActionLoadArchivedBrief{WikiID: wikiID}
	}
	key := PreviewKey{WikiID: wikiID, Query: query, UserOnly: dialog.userOnly}
	if _, cached := dialog.hits[key]; cached || (dialog.hitsPending != nil && *dialog.hitsPending == key) {
		return DashboardActionNone{}
	}
	dialog.hitsPending = &key
	return DashboardActionLoadArchivedHits{WikiID: wikiID, Query: query, UserOnly: dialog.userOnly}
}

// ApplyWikiBrief folds one fetched briefing into the open dialog's preview
// cache.
func (d *DashboardState) ApplyWikiBrief(wikiID string, markdown string) {
	dialog := resumeDialogMut(&d.mode)
	if dialog == nil {
		return
	}
	if dialog.previewPending != nil && *dialog.previewPending == wikiID {
		dialog.previewPending = nil
	}
	previews := maps.Clone(dialog.previews)
	if previews == nil {
		previews = map[string]string{}
	}
	previews[wikiID] = markdown
	dialog.previews = previews
}

// ApplyWikiHits folds one query's matching passages into the open dialog's
// cache. A nil transcript means the index no longer holds that session,
// which the pane shows the same way as a session with no match.
func (d *DashboardState) ApplyWikiHits(wikiID string, query string, userOnly bool, transcript *client.WikiHitTranscript) {
	dialog := resumeDialogMut(&d.mode)
	if dialog == nil {
		return
	}
	key := PreviewKey{WikiID: wikiID, Query: query, UserOnly: userOnly}
	if dialog.hitsPending != nil && *dialog.hitsPending == key {
		dialog.hitsPending = nil
	}
	showing := dialog.previewKey != nil && *dialog.previewKey == key
	hits := maps.Clone(dialog.hits)
	if hits == nil {
		hits = map[PreviewKey]client.WikiHitTranscript{}
	}
	if transcript != nil {
		hits[key] = *transcript
	} else {
		hits[key] = client.WikiHitTranscript{}
	}
	dialog.hits = hits
	if showing {
		// The passages are what the pane is already showing, so open it on
		// the first match rather than at the top of the excerpt.
		d.focusPreviewHit(0)
	}
}

// focusPreviewHit moves the preview pane onto hit index, reporting whether
// there was such a hit. The lines are wrapped here with the width the pane
// was last drawn at, so the stored offset is the row the reader will see.
func (d *DashboardState) focusPreviewHit(index int) bool {
	var surface *chat.SurfaceFrame
	if registered := d.frameSurfaces.Surface(chat.SurfaceIdResumePreview{}); registered != nil {
		copied := *registered
		surface = &copied
	}
	dialog := resumeDialog(d.mode)
	if dialog == nil {
		return false
	}
	lines, hitLines, ok := dialog.previewBody(d.resumeRowsField)
	if !ok || index < 0 || index >= len(hitLines) {
		return false
	}
	logical := hitLines[index]
	scroll := 0
	if surface != nil {
		width := surface.Rect.Dx()
		viewport := surface.Rect.Dy()
		total := len(wrapPreviewLines(lines, width))
		scroll = min(len(wrapPreviewLines(lines[:logical], width)), max(total-viewport, 0))
	}
	// Without a surface the pane has not been drawn yet, so its width is
	// unknown; the next frame shows the excerpt from its top.
	dialog = resumeDialogMut(&d.mode)
	if dialog == nil {
		return false
	}
	dialog.previewHit = index
	dialog.previewScroll = scroll
	return true
}

// stepPreviewHit moves step hits from the one the pane is on, stopping at
// either end, and reports whether the keystroke belonged to the pane.
func (d *DashboardState) stepPreviewHit(step int) bool {
	mode, ok := d.mode.(ModeResumeDialog)
	if !ok {
		return false
	}
	dialog := mode.ResumeDialog
	_, hitLines, ok := dialog.previewBody(d.resumeRowsField)
	if !ok || len(hitLines) == 0 {
		return false
	}
	next := min(max(dialog.previewHit+step, 0), len(hitLines)-1)
	return d.focusPreviewHit(next)
}

// wikiSearchAction asks for a new search after its inputs changed. The
// debounce and the dropping of stale answers live with the request id, not
// with a timer here.
func (d *DashboardState) wikiSearchAction() DashboardAction {
	requestID, query, userOnly, mostRecent, ok := d.NextWikiSearch()
	if !ok {
		return DashboardActionNone{}
	}
	return DashboardActionSearchArchivedSessions{RequestID: requestID, Query: query, UserOnly: userOnly, MostRecent: mostRecent, Tab: d.ResumeWikiSearchTab()}
}

// ResumeImportable is the Import list from the most recent background build.
func (d *DashboardState) ResumeImportable() []client.WikiNativeKey { return d.resumeImportable }

// ResumeWikiSearchTab is the history tab the current search answers. An empty
// query stays untabbed so the dialog still receives the index status and its
// unfiltered archive listing; a Live search needs no history answer.
func (d *DashboardState) ResumeWikiSearchTab() client.WikiSearchTab {
	dialog := resumeDialog(d.mode)
	if dialog == nil || strings.TrimSpace(dialog.search.Value()) == "" {
		return ""
	}
	return dialog.tab.wikiSearchTab()
}

// NextWikiSearch claims the next search request id for the open dialog, with
// the query it should run. ok is false when no dialog is open.
func (d *DashboardState) NextWikiSearch() (requestID uint64, query string, userOnly bool, mostRecent bool, ok bool) {
	dialog := resumeDialogMut(&d.mode)
	if dialog == nil {
		return 0, "", false, false, false
	}
	d.wikiSearchGeneration++
	dialog.wikiRequestID = d.wikiSearchGeneration
	if d.ResumeWikiSearchTab() != "" || strings.TrimSpace(dialog.search.Value()) == "" {
		dialog.wikiSearch = WikiSearchStatePending{}
	} else {
		status, _ := wikiSearchStateStatus(dialog.wikiSearch)
		dialog.wikiSearch = WikiSearchStateAnswered{Value: status}
	}
	if strings.TrimSpace(dialog.search.Value()) == "" {
		dialog.liveSearch = LiveSearchStateAnswered{Value: map[string]int{}}
	} else {
		dialog.liveSearch = LiveSearchStatePending{}
	}
	dialog.wiki = nil
	requestID, query, userOnly, mostRecent = dialog.wikiRequestID, dialog.search.String(), dialog.userOnly, dialog.mostRecent
	d.RebuildResumeRows()
	return requestID, query, userOnly, mostRecent, true
}

// RefreshWikiSearchForImportChange refreshes only tabs using Import membership.
func (d *DashboardState) RefreshWikiSearchForImportChange(before []client.WikiNativeKey) (uint64, string, bool, bool, bool) {
	dialog := resumeDialog(d.mode)
	if dialog == nil || (dialog.tab != ResumeTabImport && dialog.tab != ResumeTabArchive) || slices.Equal(before, d.resumeImportable) {
		return 0, "", false, false, false
	}
	return d.RefreshWikiSearch()
}

// RefreshWikiSearch refreshes the same query without removing the results
// under the selection.
func (d *DashboardState) RefreshWikiSearch() (requestID uint64, query string, userOnly bool, mostRecent bool, ok bool) {
	dialog := resumeDialogMut(&d.mode)
	if dialog == nil {
		return 0, "", false, false, false
	}
	d.wikiSearchGeneration++
	dialog.wikiRequestID = d.wikiSearchGeneration
	status, _ := wikiSearchStateStatus(dialog.wikiSearch)
	if d.ResumeWikiSearchTab() != "" || strings.TrimSpace(dialog.search.Value()) == "" {
		dialog.wikiSearch = WikiSearchStateRefreshing{Value: status}
	} else {
		dialog.wikiSearch = WikiSearchStateAnswered{Value: status}
	}
	switch live := dialog.liveSearch.(type) {
	case LiveSearchStateAnswered:
		dialog.liveSearch = LiveSearchStateRefreshing{Value: maps.Clone(live.Value)}
	case LiveSearchStateRefreshing:
		dialog.liveSearch = LiveSearchStateRefreshing{Value: maps.Clone(live.Value)}
	default:
		dialog.liveSearch = LiveSearchStateRefreshing{Value: map[string]int{}}
	}
	return dialog.wikiRequestID, dialog.search.String(), dialog.userOnly, dialog.mostRecent, true
}

// resyncResumeSelection keeps rowIndex pointed at the selected row after the
// list changed.
func (d *DashboardState) resyncResumeSelection() {
	dialog := resumeDialog(d.mode)
	if dialog == nil {
		return
	}
	rows := d.resumeRows()
	index := -1
	if dialog.selected != nil {
		index = slices.IndexFunc(rows, func(row ResumeRow) bool { return row.key == *dialog.selected })
	}
	if index < 0 {
		index = min(dialog.rowIndex, max(len(rows)-1, 0))
	}
	var key *ResumeRowKey
	if index < len(rows) {
		selected := rows[index].key
		key = &selected
	}
	dialog.rowIndex = index
	dialog.selected = key
	dialog.prepare(d.resumeRowsField, d.resumeRowsIdentity)
	d.syncResumePreviewKey()
}

// syncResumePreviewKey keeps the preview's scroll offset with the excerpt it
// was made for. A different transcript, or the same one under a new query,
// opens at its top and then on its first hit.
func (d *DashboardState) syncResumePreviewKey() {
	dialog := resumeDialog(d.mode)
	if dialog == nil {
		return
	}
	var key *PreviewKey
	if wikiID, ok := dialog.previewWikiID(d.resumeRowsField); ok {
		query, _ := dialog.activeQuery()
		key = &PreviewKey{WikiID: wikiID, Query: query, UserOnly: dialog.userOnly}
	}
	if (dialog.previewKey == nil) == (key == nil) && (key == nil || *dialog.previewKey == *key) {
		return
	}
	dialog.previewKey = key
	dialog.previewScroll = 0
	dialog.previewHit = 0
	d.focusPreviewHit(0)
}

// switchResumeTab moves the dialog to one tab, and answers with what the new
// tab needs fetched: the arrow keys and a click on the strip both come
// through here.
//
// The old rows remain visible until the new tab's build completes.
func (d *DashboardState) switchResumeTab(tab ResumeTab) DashboardAction {
	mode, ok := d.mode.(ModeResumeDialog)
	if !ok {
		return DashboardActionNone{}
	}
	dialog := mode.ResumeDialog
	if dialog.tab != tab {
		dialog.focusListOnArrival = len(d.resumeRowsField) == 0 && dialog.focused() != ResumeFocusSearch
		dialog.tab = tab
		dialog.selected = nil
		dialog.rowIndex = 0
		if !dialog.search.IsEmpty() {
			action := d.wikiSearchAction()
			d.resyncResumeSelection()
			d.settleResumeFocus()
			return action
		}
		d.RebuildResumeRows()
		d.resyncResumeSelection()
		d.settleResumeFocus()
	}
	return d.NextWikiPreview()
}

// settleResumeFocus puts the keyboard where the new tab's keys work: on the
// list, or on the tab strip when the list has no row to hold the focus.
//
// Without this a tab reached by arrow leaves the focus on the strip, where
// Enter is spent moving to the list rather than opening the selected row,
// and an empty list hands the focus to whichever button comes next. A person
// typing in the search box keeps it.
func (d *DashboardState) settleResumeFocus() {
	target := d.resumeFocusOutsideSearch()
	mode, ok := d.mode.(ModeResumeDialog)
	if !ok {
		return
	}
	form := &mode.form
	if form.IsFocused(ResumeFocusSearch) {
		return
	}
	form.Focus(target)
}

// resumeFocusOutsideSearch is where the keyboard belongs once it leaves the
// search box: the list, or the tab strip when the list has no row that could
// take the focus. Asking a disabled list for it would leave the box holding
// the keyboard instead.
func (d *DashboardState) resumeFocusOutsideSearch() ResumeFocus {
	if len(d.resumeRows()) == 0 {
		return ResumeFocusTabs
	}
	return ResumeFocusSessions
}

// stepResumeTab moves the dialog step tabs along the strip, wrapping around
// it.
func (d *DashboardState) stepResumeTab(step int) DashboardAction {
	mode, ok := d.mode.(ModeResumeDialog)
	if !ok {
		return DashboardActionNone{}
	}
	next := resumeTabFromIndex((mode.tab.index() + step) % resumeTabCount)
	return d.switchResumeTab(next)
}

// clearResumeSearch empties the search box and puts the unfiltered list
// back, the same rebuild deleting the last character would do.
func (d *DashboardState) clearResumeSearch() DashboardAction {
	mode, ok := d.mode.(ModeResumeDialog)
	if !ok {
		return DashboardActionNone{}
	}
	mode.search.Clear()
	action := d.wikiSearchAction()
	d.selectResumeRow(0)
	return action
}

func (d *DashboardState) selectResumeRow(index int) {
	var key *ResumeRowKey
	if rows := d.resumeRows(); index >= 0 && index < len(rows) {
		selected := rows[index].key
		key = &selected
	}
	mode, ok := d.mode.(ModeResumeDialog)
	if !ok {
		return
	}
	dialog := mode.ResumeDialog
	dialog.rowIndex = index
	dialog.selected = key
	dialog.prepare(d.resumeRowsField, d.resumeRowsIdentity)
	d.syncResumePreviewKey()
}

// selectedResumeRow is a copy of the row the open dialog points at, or nil.
func (d *DashboardState) selectedResumeRow() *ResumeRow {
	dialog := resumeDialog(d.mode)
	if dialog == nil {
		return nil
	}
	if !dialog.rowsAnswerCurrent() {
		return nil
	}
	rows := d.resumeRows()
	index, ok := selectedIndex(dialog, len(rows))
	if !ok || !dialog.tab.includes(&rows[index]) {
		return nil
	}
	row := rows[index]
	return &row
}

// scrollResumePreview moves the preview pane when a wheel notch lands on it
// or a page key is pressed with the list focused, and reports whether it
// took the event.
//
// The pane registers a scrollable surface every frame, so the last frame's
// registration carries both the hitbox and the wrapped line count the offset
// clamps against.
func (d *DashboardState) scrollResumePreview(event tea.Msg, focused ResumeFocus) bool {
	showing := false
	// The registration is last frame's, so a selection that has just moved
	// to a row without a transcript must not keep the pane's keys and
	// hitbox until the next frame.
	if mode, ok := d.mode.(ModeResumeDialog); ok {
		showing = mode.hasPreview(d.resumeRowsField)
	}
	if !showing {
		return false
	}
	registered := d.frameSurfaces.Surface(chat.SurfaceIdResumePreview{})
	if registered == nil {
		return false
	}
	surface := *registered
	viewport := surface.Rect.Dy()
	var step int
	switch event := event.(type) {
	case tea.MouseWheelMsg:
		mouse := event.Mouse()
		if !rectContains(surface.Rect, mouse.X, mouse.Y) {
			return false
		}
		switch mouse.Button {
		case tea.MouseWheelUp:
			step = -previewScrollRows
		case tea.MouseWheelDown:
			step = previewScrollRows
		default:
			return false
		}
	case tea.KeyPressMsg:
		if event.IsRepeat || resumeKeyModifiers(event.Mod) != 0 || focused != ResumeFocusSessions {
			return false
		}
		switch chat.KeyPressCode(event) {
		case tea.KeyPgUp:
			step = -max(viewport, 1)
		case tea.KeyPgDown:
			step = max(viewport, 1)
		default:
			return false
		}
	default:
		return false
	}
	mode, ok := d.mode.(ModeResumeDialog)
	if !ok {
		return false
	}
	dialog := mode.ResumeDialog
	maximum := max(surface.TotalRows-viewport, 0)
	next := min(max(dialog.previewScroll+step, 0), maximum)
	moved := next != dialog.previewScroll
	dialog.previewScroll = next
	// The gesture belongs to the pane whether or not it had room to move, so
	// a wheel at the end of the text does not fall through to the list.
	d.lastEventConsumed = moved
	return true
}

func (d *DashboardState) resumeScrollbarHandlesMouse(mouse tea.MouseMsg) bool {
	mode, ok := d.mode.(ModeResumeDialog)
	if !ok {
		return false
	}
	pointer := mode.previewScrollbar
	if pointer.IsDragging() {
		return true
	}
	click, ok := mouse.(tea.MouseClickMsg)
	if !ok || click.Button != tea.MouseLeft {
		return false
	}
	geometry, ok := pointer.Geometry()
	return ok && geometry.MaxScroll > 0 &&
		click.X == geometry.Track.Min.X &&
		click.Y >= geometry.Track.Min.Y &&
		click.Y < geometry.Track.Max.Y
}

func (d *DashboardState) handleResumeScrollbarMouse(event tea.Msg) bool {
	mouse, ok := event.(tea.MouseMsg)
	if !ok {
		return false
	}
	mode, ok := d.mode.(ModeResumeDialog)
	if !ok {
		return false
	}
	dialog := mode.ResumeDialog
	switch outcome := dialog.previewScrollbar.HandleMouse(mouse).(type) {
	case chat.ScrollbarPointerConsumed:
		return true
	case chat.ScrollbarPointerScrollTo:
		dialog.previewScroll = outcome.Offset
		return true
	case chat.ScrollbarPointerIgnored:
	}
	return false
}

func (d *DashboardState) handleResumeDialogEvent(event tea.Msg) DashboardAction {
	mode, ok := d.mode.(ModeResumeDialog)
	if !ok {
		return DashboardActionNone{}
	}
	focused := mode.focused()
	mode.focusListOnArrival = false
	if press, ok := event.(tea.KeyPressMsg); ok && !press.IsRepeat &&
		chat.KeyPressCode(press) == 'd' && resumeKeyModifiers(press.Mod) == 0 &&
		focused != ResumeFocusSearch {
		return d.beginDismissNotification()
	}
	if d.handleResumeScrollbarMouse(event) {
		return DashboardActionNone{}
	}
	if d.scrollResumePreview(event, focused) {
		return DashboardActionNone{}
	}
	// Moving between the query's matches, with the list focused. `N` comes
	// with Shift, so these cannot sit under the modifier-free block below.
	if press, ok := event.(tea.KeyPressMsg); ok && !press.IsRepeat && focused == ResumeFocusSessions {
		modifiers := resumeKeyModifiers(press.Mod)
		if modifiers == 0 || modifiers == tea.ModShift {
			step := 0
			switch chat.KeyPressCode(press) {
			case 'n', ']':
				step = 1
			case 'N', '[':
				step = -1
			}
			if step != 0 && d.stepPreviewHit(step) {
				d.lastEventConsumed = true
				return DashboardActionNone{}
			}
		}
	}
	mode, ok = d.mode.(ModeResumeDialog)
	if !ok {
		return DashboardActionNone{}
	}
	dialog := mode.ResumeDialog
	if press, ok := event.(tea.KeyPressMsg); ok && !press.IsRepeat && resumeKeyModifiers(press.Mod) == 0 {
		code := chat.KeyPressCode(press)
		// Escape peels one layer at a time: the query first, then the box's
		// hold on the keyboard, and only then the dialog. This is the order
		// the Sessions pane's own filter already uses.
		if code == tea.KeyEscape {
			if !dialog.search.IsEmpty() {
				return d.clearResumeSearch()
			}
			if focused == ResumeFocusSearch {
				target := d.resumeFocusOutsideSearch()
				if mode, ok := d.mode.(ModeResumeDialog); ok {
					mode.form.Focus(target)
				}
				return DashboardActionNone{}
			}
		}
		if focused == ResumeFocusSearch {
			if code == tea.KeyDown {
				// The checkbox sits directly under the box, so Down lands
				// there when it can take the focus.
				target := ResumeFocusSessions
				if dialog.searchEnabled() {
					target = ResumeFocusUserOnly
				}
				dialog.form.Focus(target)
				return DashboardActionNone{}
			}
			// Readline first: the arrows walk the caret through the query,
			// and reach the tab strip only when pressed against the end the
			// caret is already sitting on.
			if step, ok := tabStep(code); ok && dialog.searchCaretAtEdge(code) {
				return d.stepResumeTab(step)
			}
		} else {
			// Outside the box the strip is the dialog's left-to-right axis,
			// so the arrows reach it from the list, the strip and the
			// buttons alike, including from a list too empty to hold focus.
			if step, ok := tabStep(code); ok {
				return d.stepResumeTab(step)
			}
			switch {
			case code == '/':
				// A disabled box cannot take the focus, and asking for it
				// would leave the focus pending until it can.
				if dialog.searchEnabled() {
					dialog.form.Focus(ResumeFocusSearch)
				}
				return DashboardActionNone{}
			case code == tea.KeyDelete && focused == ResumeFocusSessions:
				return d.destroySelectedResumeRow()
			// The state letters narrow what is running, so they belong to
			// the Live tab alone: the other tabs list sessions that have no
			// current state, where every letter but `a` would match nothing.
			case chat.IsCharKeyCode(code) && dialog.tab == ResumeTabLive:
				if state, ok := sessionStateFilterFromLetter(code); ok {
					dialog.liveState = state
					d.RebuildResumeRows()
					d.selectResumeRow(0)
					return DashboardActionNone{}
				}
			}
		}
	}
	result := dialog.form.HandleAt(event, d.now())
	d.lastEventConsumed = result.Consumed
	switch interaction := result.Action.(type) {
	case chat.InteractionCancel[ResumeFocus]:
		d.CancelModal()
	case chat.InteractionEdit[ResumeFocus]:
		if interaction.ID == ResumeFocusSearch {
			chat.TextFieldApply(&dialog.search, interaction.Edit)
			action := d.wikiSearchAction()
			d.selectResumeRow(0)
			return action
		}
	case chat.InteractionToggle[ResumeFocus]:
		if interaction.ID == ResumeFocusUserOnly {
			// Toggling reruns the search exactly like an edit to the
			// query: a new request id drops stale answers, and the
			// rows rebuild only once they answer the new filter.
			dialog.userOnly = !dialog.userOnly
			action := d.wikiSearchAction()
			d.selectResumeRow(0)
			return action
		}
	case chat.InteractionSelect[ResumeFocus]:
		switch interaction.ID {
		case ResumeFocusTabs:
			return d.switchResumeTab(resumeTabFromIndex(interaction.Index))
		case ResumeFocusSessions:
			d.selectResumeRow(interaction.Index)
			return d.NextWikiPreview()
		default:
		}
	case chat.InteractionActivate[ResumeFocus]:
		switch interaction.ID {
		case ResumeFocusCancel:
			d.CancelModal()
		case ResumeFocusPreviousHit, ResumeFocusNextHit:
			step := -1
			if interaction.ID == ResumeFocusNextHit {
				step = 1
			}
			d.stepPreviewHit(step)
			if mode, ok := d.mode.(ModeResumeDialog); ok {
				mode.form.Focus(ResumeFocusSessions)
			}
			return DashboardActionNone{}
		// Enter on a query acts on its selected match, the same as Enter
		// on the list. With nothing matched it only hands the list the
		// focus.
		case ResumeFocusSearch:
			if !mode.rowsAnswerCurrent() {
				return DashboardActionNone{}
			}
			if row := d.selectedResumeRow(); row != nil {
				return d.activateSelectedResumeRow(row)
			}
			if mode, ok := d.mode.(ModeResumeDialog); ok {
				mode.form.Focus(ResumeFocusSessions)
			}
		case ResumeFocusTabs:
			dialog.form.Focus(ResumeFocusSessions)
		case ResumeFocusSessions, ResumeFocusOpen:
			return d.activateSelectedResumeRow(d.selectedResumeRow())
		case ResumeFocusDestroy:
			return d.destroySelectedResumeRow()
		case ResumeFocusCopyID:
			if row := d.selectedResumeRow(); row != nil &&
				row.unavailableReason != nil && row.key.Kind == ResumeRowKeyKindNative {
				return DashboardActionCopyNativeSessionId{NativeSessionID: row.key.ID}
			}
		case ResumeFocusSort:
			dialog.mostRecent = !dialog.mostRecent
			action := d.wikiSearchAction()
			d.selectResumeRow(0)
			return action
		case ResumeFocusUserOnly:
			// A checkbox reports InteractionToggle, handled above.
		}
	}
	return DashboardActionNone{}
}

// destroySelectedResumeRow asks for confirmation before destroying the
// selected row's session record.
func (d *DashboardState) destroySelectedResumeRow() DashboardAction {
	row := d.selectedResumeRow()
	if row == nil {
		return DashboardActionNone{}
	}
	// Destroy here removes a settled record. Ending a session that is still
	// running has its own confirmations, and they belong to the pane that
	// owns the session.
	if row.key.Kind == ResumeRowKeyKindLive {
		d.notices.Set(l10n.T("Stop or delete a running session from the Sessions pane."))
		return DashboardActionNone{}
	}
	sessionID, ok := row.sessionID()
	if !ok {
		d.notices.Set(l10n.T("Mjolnir never destroys a harness's own session."))
		return DashboardActionNone{}
	}
	d.CancelComponentPointer()
	mode, ok := d.mode.(ModeResumeDialog)
	d.mode = ModeDashboard{}
	if !ok {
		return DashboardActionNone{}
	}
	// The person has turned from resuming a row to deleting one. Both answers
	// return here, so a record that still arrives must not open its wizard.
	mode.opening = nil
	// The row is named as listed; the dashboard may not hold the record.
	confirm := newConfirmDialog(ConfirmationDestroyStopped{
		SessionID: sessionID,
		Previous:  mode,
	}).namingSession(d.resumeRowName(row))
	d.mode = ModeConfirm{&confirm}
	d.RebuildResumeRows()
	return DashboardActionNone{}
}

func (d *DashboardState) activateSelectedResumeRow(row *ResumeRow) DashboardAction {
	if row == nil {
		return DashboardActionNone{}
	}
	if reason, ok := row.status.explanation(); ok {
		d.notices.Set(unresumableNotice(reason))
		return DashboardActionNone{}
	}
	if row.unavailableReason != nil {
		if row.key.Kind == ResumeRowKeyKindNative {
			d.notices.Set(l10n.F("Cannot import: %s", *row.unavailableReason))
		} else {
			d.notices.Set(l10n.F("Cannot resume: %s", *row.unavailableReason))
		}
		return DashboardActionNone{}
	}
	if row.retryUpgrade {
		d.CancelModal()
		return DashboardActionPreviewContainerUpgrade{SessionID: row.key.ID, UpgradeOnly: true}
	}
	if row.moveRecovery != nil {
		confirm := newConfirmDialog(ConfirmationRecoverMove{Operation: *row.moveRecovery})
		d.mode = ModeConfirm{&confirm}
		return DashboardActionNone{}
	}
	switch row.key.Kind {
	case ResumeRowKeyKindLive:
		sessionID := row.key.ID
		session := d.state.Get().Sessions.GetShared(sessionID)
		if session == nil {
			d.notices.Set(l10n.T("That session is no longer running."))
			return DashboardActionNone{}
		}
		workspaceID, active := session.WorkspaceID, session.State.IsActive()
		d.CancelModal()
		if !active {
			return d.beginResumeInWorkspace(sessionID, workspaceID)
		}
		return d.focusSessionAnywhere(workspaceID, sessionID)
	case ResumeRowKeyKindHel:
		sessionID := row.key.ID
		if d.SessionRecord(sessionID) == nil {
			// The dialog lists rows, not records. Fetch the one picked and
			// open the wizard when it arrives.
			if mode, ok := d.mode.(ModeResumeDialog); ok {
				opening := sessionID
				mode.opening = &opening
			}
			return DashboardActionLoadResumeRecord{SessionID: sessionID}
		}
		d.CancelModal()
		return d.BeginResumeFor(sessionID)
	case ResumeRowKeyKindArchive:
		d.CancelModal()
		return d.beginArchiveRestore(row.key.ID, row.title, row.wikiProfile, row.wikiTarget)
	default:
		d.CancelModal()
		return DashboardActionImportSession{
			ProfileID:       row.profileID,
			NativeSessionID: row.key.ID,
			DisplayTitle:    row.title,
		}
	}
}

// RowLayout is the column widths for the row text, derived from the pane
// width.
type RowLayout struct {
	title    int
	profile  int
	origin   int
	activity int
}

// minTitleCells is room for a short title and the longest status mark,
// `  [unavailable]`, in the language on screen.
func minTitleCells() int {
	return 5 + chat.RawLine(unavailableMark()).Width()
}

// unavailableMark is the mark a row the dialog cannot open carries after its
// title.
func unavailableMark() string {
	return "  [" + l10n.T("unavailable") + "]"
}

func rowLayout(width int, tab ResumeTab) RowLayout {
	// The Live tab has no profile column, so the title also gets back the
	// two-space gap that would have separated it from the origin cell.
	profile := 0
	if tab != ResumeTabLive {
		profile = max(min(14, width/5), 6)
	}
	origin := max(min(24, width/3), 8)
	activity := max(min(lastActiveCells(), width/4), 8)
	gaps := 8
	if profile == 0 {
		gaps = 6
	}
	// The title keeps room for a status mark such as "[unavailable]". On a
	// narrow list the other columns give up cells for it, down to their
	// minimums, instead of pushing the mark past the list's edge.
	short := max(profile+origin+activity+gaps+minTitleCells()-width, 0)
	for _, column := range []struct {
		cells   *int
		minimum int
	}{{&origin, 8}, {&profile, 6}, {&activity, 8}} {
		if *column.cells == 0 {
			continue
		}
		give := min(short, max(*column.cells-column.minimum, 0))
		*column.cells -= give
		short -= give
	}
	reserved := profile + origin + activity + gaps
	return RowLayout{
		title:    max(width-reserved, 10),
		profile:  profile,
		origin:   origin,
		activity: activity,
	}
}

func nativeProjectTarget(projectDirectory string) string {
	name, ok := resumePathFileName(projectDirectory)
	if !ok {
		return localOrigin
	}
	return localOrigin + "/" + name
}

// resumePathFileName is Rust's `Path::file_name`: the last normal component,
// ignoring trailing separators and `.` components; false when the path ends
// in `..`, a root, or nothing.
func resumePathFileName(path string) (string, bool) {
	parts := strings.Split(filepath.ToSlash(path[len(filepath.VolumeName(path)):]), "/")
	for index := len(parts) - 1; index >= 0; index-- {
		switch parts[index] {
		case "", ".":
			continue
		case "..":
			return "", false
		default:
			return parts[index], true
		}
	}
	return "", false
}

// previewMinimumHeight is the least room the preview pane is worth drawing
// in: a border plus three rows of text, enough to show text past the
// briefing's blank second line. Below this the preview is hidden rather than
// drawn empty.
const previewMinimumHeight = 5

// previewRoom is the rows left for the preview once the fixed bands and the
// list's five session rows have their share.
func previewRoom(inner uv.Rectangle) int {
	return max(inner.Dy()-(resumeFixedRows+listMinimumRows+listChromeRows), 0)
}

// previewFits reports whether the dialog has room for a preview beside a
// list of five session rows. The list outranks the transcript: a terminal
// too short for both shows only the list, never an empty bordered box.
func previewFits(inner uv.Rectangle) bool {
	return previewRoom(inner) >= previewMinimumHeight
}

// previewHeight is how tall the preview pane under the list is when it
// fits: two fifths of the body, capped so the list keeps listMinimumRows
// session rows.
func previewHeight(inner uv.Rectangle) int {
	return max(min(inner.Dy()*2/5, previewRoom(inner)), previewMinimumHeight)
}

const (
	// listPanelFloor is the least the list panel keeps on a very short
	// terminal: its border, its header and two sessions. The fixed bands
	// around it stay on screen.
	listPanelFloor = 5
	// listChromeRows is the rows the list panel spends on its border and
	// column header.
	listChromeRows = 3
	// listMinimumRows is the session rows the list keeps whenever the
	// terminal is tall enough.
	listMinimumRows = 5
	// resumeFixedRows is the rows every band but the list and the preview
	// takes: tabs, search, the search controls directly under it, footer
	// and the four gaps between them and the preview.
	resumeFixedRows = 11
	// resumeDialogHeight is the dialog's requested height: the full list, the
	// preview's minimum and the fixed bands, plus the dialog border and
	// padding.
	resumeDialogHeight = 29
)

// shareControlsRow splits the search controls row between the checkbox and
// the sort button. Each keeps its full width when both fit; otherwise the
// shorter keeps its width up to half the row and the other takes the rest,
// so neither loses more than half the row and neither label disappears.
func shareControlsRow(row, first, second int) (int, int) {
	if first+second <= row {
		return first, second
	}
	half := row / 2
	switch {
	case first <= second:
		first = min(first, half)
		return first, row - first
	default:
		second = min(second, row-half)
		return row - second, second
	}
}

// resumeBands is the dialog body split into its bands: tabs, search, the
// search controls, list, optional preview, scan failures and footer.
// actionRows is the number of rows of buttons the footer holds.
func resumeBands(popup uv.Rectangle, preview bool, actionRows, failureRows int) []uv.Rectangle {
	inner := chat.DialogShellPaddedInner(popup)
	previewRows, previewGap := 0, 0
	if preview && previewFits(inner) {
		previewRows, previewGap = previewHeight(inner), 1
	}
	floor := listPanelFloor
	if failureRows > 0 {
		// On a short screen reclaim the top padding and the second session
		// row before dropping the tabs, the search field or the buttons;
		// the failure band takes one row of its own. The unpadded
		// inner area never reaches the border, however short the popup.
		if inner.Dy()-1 < listPanelFloor+2+actionRows {
			inner = chat.RectInner(popup, chat.Margin{Horizontal: 2, Vertical: 1})
			floor--
		}
		// Use the gap below a visible transcript for the first error
		// row, so scan failures never displace the preview.
		if previewRows > 0 {
			previewGap = 0
			failureRows = min(failureRows, 1+previewRows-previewMinimumHeight)
			previewRows -= failureRows - 1
		} else {
			failureRows = min(failureRows, max(1, previewRoom(inner)))
		}
	}
	// A short terminal gives the rows the list can spare to the other bands in
	// this order, so the search and the buttons are the last to go.
	spare := max(inner.Dy()-floor-failureRows, 0)
	take := func(rows int) int {
		rows = min(rows, spare)
		spare -= rows
		return rows
	}
	search, footer, tabs, controls := take(1), take(actionRows), take(1), take(1)
	listGap, footerGap, tabsGap := take(1), take(1), take(1)
	footer += take(4 - actionRows)
	constraints := []chat.Constraint{
		chat.ConstraintLength(tabs), chat.ConstraintLength(tabsGap),
		chat.ConstraintLength(search), chat.ConstraintLength(0), // directly above its controls
		chat.ConstraintLength(controls), chat.ConstraintLength(listGap),
		chat.ConstraintMin(floor), chat.ConstraintLength(footerGap),
		chat.ConstraintLength(previewRows), chat.ConstraintLength(previewGap),
		chat.ConstraintLength(failureRows), chat.ConstraintLength(0),
		chat.ConstraintLength(footer),
	}
	bands := chat.VerticalLayout(constraints...).Split(inner)
	var stepped []uv.Rectangle
	for index := 0; index < len(bands); index += 2 {
		stepped = append(stepped, bands[index])
	}
	return stepped
}

func resumeSessionsPane(area uv.Rectangle, dialog *ResumeDialog, rows []ResumeRow) uv.Rectangle {
	popup := centeredRect(84, resumeDialogHeight, area)
	inner := chat.DialogShellPaddedInner(popup)
	return resumeBands(popup, dialog.hasPreview(rows), dialog.actionRows(rows, inner.Dx()), len(dialog.scanFailures(inner.Dx())))[3]
}

// actionRows is how many rows of buttons the footer needs at width. An
// unavailable import gets a second row for its explanation when the row of
// Cancel, Copy session ID and the longest import label, one cell between
// buttons, with two cells to spare, would overflow.
func (d *ResumeDialog) actionRows(rows []ResumeRow, width int) int {
	index, ok := selectedIndex(d, len(rows))
	if !ok || rows[index].key.Kind != ResumeRowKeyKindNative || rows[index].unavailableReason == nil {
		return 1
	}
	rowCells := 2 + 2
	for _, label := range []string{l10n.T("Cancel"), l10n.T("Copy session ID"), l10n.T("Cannot import: missing Git repo")} {
		rowCells += chat.ButtonColumnWidth([]chat.ButtonSpec[ResumeFocus]{{Label: label}})
	}
	if width < rowCells {
		return 2
	}
	return 1
}

func renderResumeDialog(frame *chat.Frame, area uv.Rectangle, dashboard *DashboardState, dialog *ResumeDialog, surfaces *chat.FrameSurfaces) {
	popup := centeredModal(frame, surfaces, 84, resumeDialogHeight, area)
	inner := chat.DialogShellPaddedInner(popup)
	listRows := dashboard.resumeRows()
	previewLines, hitLines, hasPreview := dialog.previewBody(listRows)
	failures := dialog.scanFailures(inner.Dx())
	actionRows := dialog.actionRows(listRows, inner.Dx())
	rows := resumeBands(popup, hasPreview, actionRows, len(failures))
	previewBand, failureArea, footerBand := rows[4], rows[5], rows[6]

	form := &dialog.form
	form.BeginFrame()
	titleLine := dismissibleModalTitle(&form.Form, popup, l10n.T("Sessions"), chat.Title(true), true)
	if len(failures) == 0 {
		frame.RenderWidget(chat.Modal().WithTitle(titleLine), popup)
	} else {
		viewport := renderScrollingModal(frame, form, popup, chat.Modal().WithTitle(titleLine), failureArea, len(failures), nil)
		renderViewportText(frame, viewport, dialogsParagraph(failures), 0, len(failures))
	}
	tabLabels := resumeTabLabels(dashboard, dialog)
	chat.TabStripRender(frame, rows[0], tabLabels, dialog.tab.index(), "", &form.Form, ResumeFocusTabs)
	searchFocused := form.IsFocused(ResumeFocusSearch)
	searchArea := uv.Rect(rows[1].Min.X, rows[1].Min.Y, rows[1].Dx(), min(rows[1].Dy(), 1))
	searchLabel := l10n.T("Search: ")
	labelWidth := min(chat.RawLine(searchLabel).Width(), searchArea.Dx())
	frame.RenderWidget(
		chat.RawLine(searchLabel),
		uv.Rect(searchArea.Min.X, searchArea.Min.Y, labelWidth, searchArea.Dy()),
	)
	fieldArea := uv.Rect(
		searchArea.Min.X+labelWidth,
		searchArea.Min.Y,
		searchArea.Dx()-labelWidth,
		searchArea.Dy(),
	)
	// An incompatible index cannot answer history searches.
	if placeholder, ok := dialog.searchPlaceholder(); ok {
		form.Register(ResumeFocusSearch, chat.ControlKindTextField{}, fieldArea, false)
		frame.RenderWidget(
			chat.NewParagraph(chat.TextFrom(chat.StyledLine(
				truncateToCells(placeholder, fieldArea.Dx(), TruncateSummary),
				chat.Style{}.Foreground(chat.ThemePalette().Muted),
			))),
			fieldArea,
		)
	} else {
		chat.TextFieldRender(frame, fieldArea, &dialog.search, &form.Form, ResumeFocusSearch)
	}
	sortLabel := dialog.sortLabel()
	userOnlyLabel := l10n.T("User messages only")
	userOnlyWidth, sortWidth := shareControlsRow(
		rows[2].Dx(),
		chat.RawLine(chat.CheckboxMarker(dialog.userOnly)+" "+userOnlyLabel).Width()+2,
		chat.RawLine("  "+sortLabel+"  ").Width(),
	)
	userOnlyArea := uv.Rect(rows[2].Min.X, rows[2].Min.Y, userOnlyWidth, rows[2].Dy())
	chat.CheckboxRender(frame, userOnlyArea, userOnlyLabel, dialog.userOnly, dialog.searchEnabled(), &form.Form, ResumeFocusUserOnly)
	sortArea := uv.Rect(rows[2].Min.X+userOnlyWidth, rows[2].Min.Y, sortWidth, rows[2].Dy())
	chat.ButtonRender(frame, sortArea, sortLabel, dialog.sortEnabled(), &form.Form, ResumeFocusSort)
	sessionsFocused := form.IsFocused(ResumeFocusSessions)
	block := chat.Panel(sessionsFocused || searchFocused).WithTitle(resumeListTitle(
		dashboard,
		dialog,
		len(listRows),
		rows[3].Dx(),
	))
	listArea := block.Inner(rows[3])
	// Registered after the dialog body so a drag over the rows selects the
	// list rather than the popup around it.
	surfaces.Push(chat.SurfaceFrameFixed(chat.SurfaceIdResumeList{}, listArea))
	frame.RenderWidget(block, rows[3])
	tableRows := chat.VerticalLayout(chat.ConstraintLength(1), chat.ConstraintMin(1)).Split(listArea)
	headerArea := uv.Rect(
		tableRows[0].Min.X+2,
		tableRows[0].Min.Y,
		max(tableRows[0].Dx()-2, 0),
		tableRows[0].Dy(),
	)
	listArea = tableRows[1]
	layout := rowLayout(max(listArea.Dx()-2, 0), dialog.tab)
	frame.RenderWidget(chat.NewParagraph(chat.TextFrom(resumeHeaderLine(&layout, dialog.tab))), headerArea)
	now := displayNow()
	if len(listRows) == 0 {
		var message string
		searchEmpty := dialog.search.IsEmpty()
		switch {
		case dialog.tab == ResumeTabImport && dialog.isScanning():
			message = l10n.T("Scanning native sessions…")
		// Under a state filter the filter emptied the list, so say which.
		case dialog.tab == ResumeTabLive && searchEmpty:
			if dialog.liveState != nil {
				message = l10n.F("No %s sessions", dialog.liveState.label())
			} else {
				message = l10n.T("No live sessions")
			}
		case dialog.tab == ResumeTabHel && searchEmpty:
			message = l10n.T("No suspended sessions")
		case dialog.tab == ResumeTabImport && searchEmpty:
			message = l10n.T("No importable sessions")
		case dialog.tab == ResumeTabArchive && searchEmpty:
			message = l10n.T("No archived sessions")
		default:
			message = emptySearchMessage(dialog)
		}
		frame.RenderWidget(chat.RawLine(message), listArea)
		form.Register(ResumeFocusSessions, chat.ControlKindChoiceList{Len: 0, Selected: 0}, listArea, false)
	} else {
		chat.ChoiceListRenderWindowed(frame, listArea, len(listRows), dialog.rowIndex, chat.ListIdentity(dashboard.resumeRowsIdentity), func(index int) chat.Line {
			return dashboard.resumeRowLine(&listRows[index], &layout, listArea.Dx(), now)
		}, &form.Form, ResumeFocusSessions)
		// Tab away from the list to page through scan failures.
		form.SetListKeepsPageKeys(ResumeFocusSessions)
	}
	renderSessionScrollbar(
		frame,
		rows[3],
		len(listRows),
		form.ListOffset(ResumeFocusSessions),
		max(listArea.Dy(), 1),
	)

	if previewBand.Dy() > 0 {
		_, active := dialog.activeQuery()
		var title string
		switch hits := len(hitLines); {
		case !active:
			title = " " + l10n.T("Archived transcript") + " "
		case hits == 0:
			title = " " + l10n.T("Transcript · no hits") + " "
		default:
			title = " " + l10n.F("Transcript · hit %d/%d", min(dialog.previewHit, hits-1)+1, hits) + " "
		}
		previewBlock := chat.Panel(false).WithTitle(chat.RawLine(title))
		body := previewBlock.Inner(previewBand)
		frame.RenderWidget(previewBlock, previewBand)
		if len(hitLines) > 0 && previewBand.Dx() >= 30 {
			for _, button := range []struct {
				id        ResumeFocus
				label     string
				fromRight int
				enabled   bool
			}{
				{ResumeFocusPreviousHit, "↑", 8, dialog.previewHit > 0},
				{ResumeFocusNextHit, "↓", 4, dialog.previewHit+1 < len(hitLines)},
			} {
				buttonArea := uv.Rect(previewBand.Max.X-button.fromRight, previewBand.Min.Y, 3, 1)
				form.Register(button.id, chat.ControlKindButton{}, buttonArea, button.enabled)
				var style chat.Style
				switch {
				case !button.enabled:
					style = chat.Muted()
				case form.IsFocused(button.id) || form.IsArmed(button.id):
					style = chat.FocusControl()
				default:
					style = chat.Actionable()
				}
				frame.RenderWidget(
					chat.NewParagraph(chat.RawText(fmt.Sprintf("[%s]", button.label))).WithStyle(style),
					buttonArea,
				)
			}
		}
		// Wrapped here rather than by the paragraph, so the scroll offset,
		// the clamp and the scrollbar all count the same rows.
		wrapped := wrapPreviewLines(previewLines, body.Dx())
		viewport := body.Dy()
		length := len(wrapped)
		offset := min(dialog.previewScroll, max(length-viewport, 0))
		surfaces.Push(chat.SurfaceFrameScrollable(
			chat.SurfaceIdResumePreview{},
			body,
			offset,
			max(length, viewport),
		))
		frame.RenderWidget(
			chat.NewParagraph(chat.TextFrom(wrapped...)).WithScroll(min(offset, math.MaxUint16), 0),
			body,
		)
		renderSessionScrollbar(frame, previewBand, length, offset, max(viewport, 1))
		dialog.previewScrollbar.SetGeometry(sessionScrollbarGeometry(
			previewBand,
			length,
			offset,
			max(viewport, 1),
		))
	} else {
		dialog.previewScrollbar.Clear()
	}
	var selected *ResumeRow
	if index, ok := selectedIndex(dialog, len(listRows)); ok {
		selected = &listRows[index]
	}
	var footer []chat.Line
	if selected != nil {
		text := selected.details
		if id, ok := selected.sessionID(); ok {
			if _, dismissible := dashboard.failureTarget(id); dismissible {
				text = l10n.T("d: dismiss failure") + " · " + selected.details
			}
		}
		footer = append(footer, chat.StyledLine(
			truncateToCells(text, footerBand.Dx(), TruncateSummary),
			chat.Style{}.Foreground(chat.ThemePalette().Muted),
		))
	}
	buttons := []chat.ButtonSpec[ResumeFocus]{{ID: ResumeFocusCancel, Label: l10n.T("Cancel"), Enabled: true}}
	var unavailableImport *string
	missingGitRepo := false
	if selected != nil && selected.key.Kind == ResumeRowKeyKindNative {
		unavailableImport = selected.unavailableReason
		missingGitRepo = selected.missingGitRepo
	}
	if unavailableImport != nil {
		buttons = append(buttons, chat.ButtonSpec[ResumeFocus]{ID: ResumeFocusCopyID, Label: l10n.T("Copy session ID"), Enabled: true})
	}
	importLabel := l10n.T("Import")
	if unavailableImport != nil {
		if missingGitRepo {
			importLabel = l10n.T("Cannot import: missing Git repo")
		} else {
			importLabel = l10n.T("Cannot import")
		}
	}
	if dialog.tab == ResumeTabHel {
		buttons = append(buttons, chat.ButtonSpec[ResumeFocus]{
			ID:      ResumeFocusDestroy,
			Label:   l10n.T("Destroy"),
			Enabled: dialog.canDestroy(listRows),
		})
	}
	var openLabel string
	switch dialog.tab {
	case ResumeTabLive:
		openLabel = l10n.T("Open")
	case ResumeTabHel:
		if selected != nil && selected.retryUpgrade {
			openLabel = l10n.T("Retry upgrade")
		} else {
			openLabel = l10n.T("Resume")
		}
	case ResumeTabImport:
		openLabel = importLabel
	default:
		openLabel = l10n.T("Restore")
	}
	buttons = append(buttons, chat.ButtonSpec[ResumeFocus]{
		ID:      ResumeFocusOpen,
		Label:   openLabel,
		Enabled: dialog.canOpen(listRows),
	})
	footer = chat.WrapLines(footer, footerBand.Dx())
	noteHeight := min(len(footer), max(footerBand.Dy()-(actionRows+1), 0))
	noteArea := uv.Rect(
		footerBand.Min.X,
		max(footerBand.Max.Y-(actionRows+1+noteHeight), 0),
		footerBand.Dx(),
		noteHeight,
	)
	frame.RenderWidget(
		chat.NewParagraph(chat.TextFrom(footer...)).WithAlignment(chat.AlignmentCenter),
		noteArea,
	)
	// A footer without a row for the explanation keeps the buttons that work.
	buttonArea := uv.Rect(
		footerBand.Min.X,
		max(footerBand.Max.Y-actionRows, footerBand.Min.Y),
		footerBand.Dx(),
		min(footerBand.Dy(), 1),
	)
	if actionRows > 1 {
		form.RenderActions(frame, buttonArea, buttons[:2])
		explanationArea := uv.Rect(
			buttonArea.Min.X,
			buttonArea.Max.Y,
			buttonArea.Dx(),
			min(footerBand.Max.Y-buttonArea.Max.Y, 1),
		)
		form.RenderActions(frame, explanationArea, buttons[2:])
	} else {
		form.RenderActions(frame, buttonArea, buttons)
	}
	form.EndFrame(ResumeFocusSessions)
}

// resumeTabLabels is the tab labels: an Import spinner and, during a query,
// match counts.
func resumeTabLabels(dashboard *DashboardState, dialog *ResumeDialog) []string {
	searching := !dialog.search.IsEmpty()
	labels := make([]string, 0, resumeTabCount)
	for _, tab := range []struct {
		tab  ResumeTab
		name string
	}{
		{ResumeTabLive, l10n.Tc("resume dialog tab", "Live")},
		{ResumeTabHel, l10n.Tc("resume dialog tab", "Suspended")},
		{ResumeTabImport, l10n.Tc("resume dialog tab", "Import")},
		{ResumeTabArchive, l10n.Tc("resume dialog tab", "Archived")},
	} {
		label := " " + tab.name
		if tab.tab == ResumeTabLive && dialog.liveState != nil {
			label += " · " + dialog.liveState.label()
		}
		// Only the open history tab was searched; hidden history tabs have no
		// count to show. Live always has its own independent count.
		if searching && (tab.tab == ResumeTabLive || tab.tab == dialog.tab) {
			if dialog.countsCurrent() {
				label += fmt.Sprintf(" · %d", dashboard.resumeHitCount(tab.tab))
			} else {
				label += " · …"
			}
		}
		if tab.tab == ResumeTabImport && dialog.isScanning() {
			label += " " + chat.CompactFrame(dashboard.config.Get().Spinner, uint64(time.Since(dialog.openedAt).Milliseconds()))
		}
		label += " "
		labels = append(labels, label)
	}
	return labels
}

// resumeListTitle is the list panel's title: what the tab lists, how the
// current search is going, and, on Import, whether the native scan is still
// running.
func resumeListTitle(dashboard *DashboardState, dialog *ResumeDialog, rows int, width int) chat.Line {
	spinner := dashboard.config.Get().Spinner
	elapsed := uint64(time.Since(dialog.openedAt).Milliseconds())
	spans := []chat.Span{chat.RawSpan(" ")}
	_, wikiRefreshing := dialog.wikiSearch.(WikiSearchStateRefreshing)
	_, liveRefreshing := dialog.liveSearch.(LiveSearchStateRefreshing)
	_, wikiFailed := dialog.wikiSearch.(WikiSearchStateFailed)
	_, liveFailed := dialog.liveSearch.(LiveSearchStateFailed)
	_, syncLabelled := dialog.sync.Label()
	refreshing := (wikiRefreshing || liveRefreshing) && !wikiFailed && !liveFailed && !syncLabelled
	historyTab := dialog.tab == ResumeTabHel || dialog.tab == ResumeTabImport
	var historyNotice []chat.Span
	if historyTab {
		switch history := dialog.history.(type) {
		case HistoryLoadLoading:
			historyNotice = []chat.Span{
				chat.CompactSpan(spinner, elapsed),
				chat.RawSpan(" " + l10n.T("Loading suspended sessions…")),
			}
		case HistoryLoadFailed:
			historyNotice = []chat.Span{chat.RawSpan(l10n.F("Could not list suspended sessions: %s", history.Value))}
		case HistoryLoadLoaded:
		}
	}
	switch {
	case historyNotice != nil:
		spans = append(spans, historyNotice...)
	case refreshing:
		// The final read's status is appended below, just like sync
		// progress.
	case dialog.search.IsEmpty():
		// A state filter replaces "every workspace": the list is still every
		// workspace's, and what it is narrowed to is the news.
		switch dialog.tab {
		case ResumeTabLive:
			if dialog.liveState != nil {
				spans = append(spans, chat.RawSpan(l10n.F("Live sessions · %s · newest first", dialog.liveState.label())))
			} else {
				spans = append(spans, chat.RawSpan(l10n.T("Live sessions · every workspace · newest first")))
			}
		case ResumeTabHel:
			spans = append(spans, chat.RawSpan(l10n.T("Suspended sessions · newest first")))
		case ResumeTabImport:
			spans = append(spans, chat.RawSpan(l10n.T("Importable sessions · newest first")))
		case ResumeTabArchive:
			spans = append(spans, chat.RawSpan(l10n.T("Archived sessions · newest first")))
		}
	case dialog.tab == ResumeTabLive:
		spans = append(spans, chat.RawSpan(resumeMatchCountOrUpdating(dialog, rows)))
		switch live := dialog.liveSearch.(type) {
		case LiveSearchStatePending, LiveSearchStateRefreshing:
			spans = append(spans, chat.CompactSpan(spinner, elapsed), chat.RawSpan(" "+l10n.T("Searching conversations…")))
		case LiveSearchStateFailed:
			spans = append(spans, chat.RawSpan(" · "+l10n.F("Conversation search failed: %s", live.Value)))
		case LiveSearchStateAnswered:
		}
	default:
		switch wiki := dialog.wikiSearch.(type) {
		case WikiSearchStatePending, WikiSearchStateRefreshing:
			spans = append(spans, chat.CompactSpan(spinner, elapsed), chat.RawSpan(" "+l10n.T("Searching…")))
		case WikiSearchStateFailed:
			spans = append(spans, chat.RawSpan(l10n.F("Search failed: %s", wiki.Value)))
		case WikiSearchStateAnswered:
			spans = append(spans, chat.RawSpan(resumeMatchCountOrUpdating(dialog, rows)))
		}
	}
	indexMismatch := false
	switch wiki := dialog.wikiSearch.(type) {
	case WikiSearchStateFailed:
		if dialog.search.IsEmpty() {
			spans = append(spans, chat.RawSpan(" · "+l10n.F("Search failed: %s", wiki.Value)))
		}
	case WikiSearchStateAnswered:
		if wiki.Value.State == client.WikiIndexStateVersionMismatch {
			indexMismatch = true
			spans = append(spans, chat.RawSpan(" · "+l10n.T("history index from a newer version")))
		}
	default:
	}
	var progress chat.Line
	haveProgress := true
	if refreshing {
		progress = chat.LineFrom(chat.RawSpan(l10n.T("Searching…")))
	} else {
		progress, haveProgress = dialog.sync.Line(spinner)
	}
	if haveProgress {
		if chat.LineFrom(spans...).Width()+progress.Width()+4 > max(width-2, 0) {
			prefix := " "
			_, historyFailed := dialog.history.(HistoryLoadFailed)
			_, historyLoading := dialog.history.(HistoryLoadLoading)
			if historyTab && historyFailed {
				prefix += l10n.T("History failed · Sync:") + " "
			} else if historyTab && historyLoading {
				prefix += l10n.T("Loading history") + " · "
			}
			if indexMismatch {
				prefix += l10n.T("Index mismatch") + " · "
			}
			room := max(width-(chat.RawSpan(prefix).Width()+3), 0)
			var fitted chat.Line
			fits := true
			if refreshing {
				fitted = progress
			} else {
				fitted, fits = dialog.sync.LineFitting(spinner, room)
			}
			if fits {
				fitted.Spans = append(append([]chat.Span{chat.RawSpan(prefix)}, fitted.Spans...), chat.RawSpan(" "))
				return fitted
			}
		}
		if len(spans) > 1 {
			spans = append(spans, chat.RawSpan(" · "))
		}
		spans = append(spans, progress.Spans...)
	}
	if dialog.tab == ResumeTabImport && dialog.isScanning() {
		scanned, total := dialog.scanProgress()
		// Counts only while they show work left. Before a profile or its
		// next native home reports a total, n/n would look finished.
		scanning := " " + l10n.T("scanning…")
		if scanned < total {
			scanning = " " + l10n.F("scanning %d/%d", scanned, total)
		}
		spans = append(spans,
			chat.RawSpan(" · "),
			chat.CompactSpan(spinner, elapsed),
			chat.RawSpan(scanning),
		)
	}
	if dashboard.resumeBuildInFlight != nil || dashboard.resumeBuildDirty {
		spans = append(spans, chat.RawSpan(" · "+l10n.T("Updating…")))
	}
	spans = append(spans, chat.RawSpan(" "))
	return chat.LineFrom(spans...)
}

// resumeMatchCountOrUpdating is the match count once the rows answer the
// query on screen, and a pending note until then.
func resumeMatchCountOrUpdating(dialog *ResumeDialog, rows int) string {
	if dialog.rowsAnswerCurrent() {
		return matchCount(rows)
	}
	return l10n.T("Updating…")
}

// matchCount is how many rows the query matched, counted in the reader's own
// grammar.
func matchCount(rows int) string {
	return l10n.Count(rows, "%d match", "%d matches", rows)
}

func emptySearchMessage(dialog *ResumeDialog) string {
	if dialog.tab == ResumeTabLive {
		return l10n.T("No matching live sessions")
	}
	return l10n.T("No matching sessions")
}

// hitRoleLabel is the label and colour a matching message carries, in the
// same two colours the conversation view gives those roles. The roles are
// the briefing's own: anything else, such as the one-line message an error
// is shown as, carries no label. Tool messages never reach here, because a
// run of them is collapsed into a single line before any text is laid out.
func hitRoleLabel(role string) (string, chat.Color, bool) {
	switch role {
	case "user":
		return l10n.T("User: "), chat.ThemePalette().Accent, true
	case "assistant":
		return l10n.T("Assistant: "), chat.ThemePalette().Secondary, true
	}
	return "", 0, false
}

func omittedMarker(messages int) string {
	return l10n.Count(messages, "*[… %d message omitted …]*", "*[… %d messages omitted …]*", messages)
}

// hitBlockLines appends one matching message as lines of spans, with the
// matched ranges styled and the logical line each match starts on collected
// for hit navigation.
//
// block.Hits are byte ranges into the whole message, so a match that
// straddles a newline is split across the lines it covers and only its first
// line counts as the hit's position.
func hitBlockLines(block *client.WikiHitBlock, lines *[]chat.Line, hitLines *[]int) {
	hitStyle := chat.Style{}.Foreground(chat.ThemePalette().Accent).Bold()
	var prefix *chat.Span
	if label, color, ok := hitRoleLabel(block.Role); ok {
		span := chat.StyledSpan(label, chat.Style{}.Foreground(color))
		prefix = &span
	}
	start := 0
	for _, text := range strings.Split(block.Text, "\n") {
		end := start + len(text)
		var spans []chat.Span
		if prefix != nil {
			spans = append(spans, *prefix)
			prefix = nil
		}
		cursor := start
		for _, hit := range block.Hits {
			hitStart, hitEnd := hit[0], hit[1]
			from := max(hitStart, cursor)
			to := min(hitEnd, end)
			if from >= to {
				continue
			}
			if from > cursor {
				spans = append(spans, chat.RawSpan(block.Text[cursor:from]))
			}
			if hitStart >= start {
				*hitLines = append(*hitLines, len(*lines))
			}
			spans = append(spans, chat.StyledSpan(block.Text[from:to], hitStyle))
			cursor = to
		}
		if cursor < end {
			spans = append(spans, chat.RawSpan(block.Text[cursor:end]))
		}
		*lines = append(*lines, chat.LineFrom(spans...))
		// Past the newline that ended this line.
		start = end + 1
	}
	if block.Truncated {
		*lines = append(*lines, chat.StyledLine(
			l10n.T("[… truncated …]"),
			chat.Style{}.Foreground(chat.ThemePalette().Muted),
		))
	}
}

// toolRole is the briefing's name for a tool message.
const toolRole = "tool"

// toolRunLabel is what a run of consecutive tool messages is shown as. The
// preview is there to remind the reader what the session was about, and
// tool output is the part they did not write and would scroll past.
const toolRunLabel l10n.Text = "[tool calls]"

// hitTranscriptLines is the matching passages as logical lines of spans,
// with the logical line each hit starts on.
func hitTranscriptLines(transcript *client.WikiHitTranscript) ([]chat.Line, []int) {
	muted := chat.Style{}.Foreground(chat.ThemePalette().Muted)
	if len(transcript.Blocks) == 0 {
		return []chat.Line{chat.StyledLine(l10n.T("No matching passages"), muted)}, nil
	}
	var lines []chat.Line
	var hitLines []int
	collapsingTools := false
	for index := range transcript.Blocks {
		block := &transcript.Blocks[index]
		isTool := block.Role == toolRole
		// A second tool message in the same run adds nothing to the one line
		// already standing in for the run. A run does end at a group
		// boundary, which the omitted marker announces.
		if isTool && collapsingTools && block.OmittedBefore == 0 {
			continue
		}
		if len(lines) > 0 {
			lines = append(lines, chat.RawLine(""))
		}
		if block.OmittedBefore > 0 {
			lines = append(lines, chat.StyledLine(omittedMarker(block.OmittedBefore), muted))
		}
		if isTool {
			lines = append(lines, chat.StyledLine(toolRunLabel.T(), muted))
		} else {
			hitBlockLines(block, &lines, &hitLines)
		}
		collapsingTools = isTool
	}
	if transcript.OmittedAfter > 0 {
		lines = append(lines, chat.StyledLine(omittedMarker(transcript.OmittedAfter), muted))
	}
	return lines, hitLines
}

// wrapPreviewLines wraps preview lines to width cells, keeping each span's
// style.
//
// The pane wraps its own text so the wrapped row count is exact: the scroll
// offset, the clamp and the scrollbar all count the rows the renderer draws.
// Continuation rows are not indented, so a wrapped passage stays flush with
// the pane's left edge.
func wrapPreviewLines(lines []chat.Line, width int) []chat.Line {
	return chat.WrapLines(lines, min(max(width, 1), math.MaxUint16))
}

func resumeHeaderLine(layout *RowLayout, tab ResumeTab) chat.Line {
	style := chat.Style{}.Foreground(chat.ThemePalette().Muted).Bold()
	originLabel := l10n.T("TARGET")
	if tab == ResumeTabLive {
		originLabel = l10n.T("WORKSPACE")
	}
	var spans []chat.Span
	// A zero-width profile column means the tab has none; drop its cell and
	// separator together so no stray gap opens at the left of every row.
	if layout.profile > 0 {
		spans = append(spans, chat.StyledSpan(paddedCell(l10n.T("PROFILE"), layout.profile), style), chat.RawSpan("  "))
	}
	spans = append(spans,
		chat.StyledSpan(paddedCell(originLabel, layout.origin), style),
		chat.RawSpan("  "),
		chat.StyledSpan(paddedCell(l10n.T("LAST ACTIVE"), layout.activity), style),
		chat.RawSpan("  "),
		chat.StyledSpan(truncateToCells(l10n.T("SESSION"), layout.title, TruncateSummary), style),
	)
	return chat.LineFrom(spans...)
}

// paddedCell is text cut and padded to width terminal cells.
func paddedCell(text string, width int) string {
	cut := truncateToCells(text, width, TruncateSummary)
	return cut + strings.Repeat(" ", max(width-chat.RawLine(cut).Width(), 0))
}

func (d *DashboardState) resumeRowName(row *ResumeRow) chat.SessionName {
	if row.key.Kind == ResumeRowKeyKindLive {
		if session := d.state.Get().Sessions.GetShared(row.key.ID); session != nil {
			return d.sessionName(session)
		}
	}
	return chat.SessionName{Title: row.title, Suffix: row.titleSuffix}
}

func (d *DashboardState) resumeRowLine(row *ResumeRow, layout *RowLayout, width int, now time.Time) chat.Line {
	palette := chat.ThemePalette()
	titleStyle := chat.Style{}.Foreground(palette.Warning)
	if row.status.isRecoverable() {
		titleStyle = chat.Style{}.Bold()
	}
	var origin chat.Span
	if warning, ok := row.status.warning(); ok {
		origin = chat.StyledSpan(
			warning+strings.Repeat(" ", max(layout.origin-chat.RawLine(warning).Width(), 0)),
			chat.Style{}.Foreground(palette.Warning),
		)
	} else {
		origin = chat.StyledSpan(
			paddedCell(row.origin, layout.origin),
			chat.Style{}.Foreground(palette.Accent),
		)
	}
	marks := ""
	if row.unavailableReason != nil {
		marks += unavailableMark()
	}
	if operation := row.moveRecovery; operation != nil {
		if operation.QueueAdmissionIncomplete() {
			marks += "  [" + l10n.T("move queue needs retry") + "]"
		} else {
			marks += "  [" + l10n.T("move needs recovery") + "]"
		}
	}
	var spans []chat.Span
	// Matches the zero-width rule in resumeHeaderLine, so header and rows
	// agree on the same layout.
	if layout.profile > 0 {
		spans = append(spans,
			chat.StyledSpan(paddedCell(row.profileID, layout.profile), chat.Style{}.Foreground(palette.Secondary)),
			chat.RawSpan("  "),
		)
	}
	spans = append(spans,
		origin,
		chat.RawSpan("  "),
		chat.StyledSpan(
			paddedCell(formatLastActive(now, row.lastActivityMs), layout.activity),
			chat.Style{}.Foreground(palette.Muted),
		),
		chat.RawSpan("  "),
	)
	marker := ""
	if row.publication != nil {
		switch *row.publication {
		case core.PublicationStateUnpublished:
			marker = "↑ "
		case core.PublicationStateUnknown:
			marker = "? "
		default:
		}
	}
	name := d.resumeRowName(row)
	markWidth := cellWidth(marks)
	room := layout.title - cellWidth(marker) - markWidth
	if idWidth := name.ShortIDWidth(); idWidth > 0 {
		// The column minima and localized warnings can push the title
		// past the list edge. Let earlier columns yield to the ID and
		// status marks, keeping a gap after any remaining columns.
		prefix := chat.LineFrom(spans...)
		if width < idWidth+cellWidth(marker) {
			marker = ""
		}
		available := width - cellWidth(marker) - markWidth
		prefixWidth := prefix.Width()
		room = min(room, available-prefixWidth)
		room = max(room, min(idWidth, width))
		if budget := available - room; prefixWidth > budget {
			spans = chat.ClipLineToWidth(prefix, max(budget-1, 0)).Spans
			if len(spans) > 0 {
				spans = append(spans, chat.RawSpan(" "))
			}
		}
	}
	if marker != "" {
		spans = append(spans, chat.StyledSpan(marker, chat.Style{}.Foreground(palette.Warning)))
	}
	spans = append(spans,
		chat.StyledSpan(name.Fit(max(room, 0), TruncateSummary), titleStyle),
		chat.StyledSpan(marks, chat.Style{}.Foreground(palette.Muted)),
	)
	return chat.LineFrom(spans...)
}

// ResumeScanProfiles lists the enabled native scans pending for Sessions.
func ResumeScanProfiles(config core.Config) []ImportProfileOption {
	return ResumeProfilePlaceholders(func(yield func(string, core.HarnessKind) bool) {
		for id, profile := range config.EnabledProfiles() {
			if !yield(id, profile.Kind) {
				return
			}
		}
	})
}

// ResumeProfilePlaceholders is placeholder entries so every configured
// profile shows before its scan reports anything.
func ResumeProfilePlaceholders(profiles iter.Seq2[string, core.HarnessKind]) []ImportProfileOption {
	var placeholders []ImportProfileOption
	for profileID, harnessKind := range profiles {
		placeholders = append(placeholders, ImportProfileOption{
			ProfileID:   profileID,
			HarnessKind: harnessKind,
			Scan:        ImportScanPending{},
		})
	}
	return placeholders
}

// maxChronoTimestampMs is the last instant chrono's
// `DateTime::from_timestamp_millis` accepts (+262142-12-31T23:59:59.999Z).
// A later activity time is unknown, as it is in Rust.
var maxChronoTimestampMs = time.Date(262142, time.December, 31, 23, 59, 59, 999_000_000, time.UTC).UnixMilli()

// resumeKeyModifiers is a key press's modifiers as crossterm reports them:
// Caps Lock, Num Lock and Scroll Lock are key state there, not modifiers.
func resumeKeyModifiers(modifiers tea.KeyMod) tea.KeyMod {
	return modifiers &^ (tea.ModCapsLock | tea.ModNumLock | tea.ModScrollLock)
}

func compareResumeRowsNewestFirst(left, right ResumeRow) int {
	if order := cmp.Compare(right.lastActivityMs, left.lastActivityMs); order != 0 {
		return order
	}
	return left.key.compare(right.key)
}

// sortResumeRowsNewestFirst orders rows newest first, with the key breaking
// ties so the order holds still between rebuilds.
func sortResumeRowsNewestFirst(rows []ResumeRow) {
	slices.SortStableFunc(rows, compareResumeRowsNewestFirst)
}

// resumeHitCount is how many rows the current query matched on tab (Rust's
// `resume_hit_counts[tab.index()]`); zero before the first rebuild.
func (d *DashboardState) resumeHitCount(tab ResumeTab) int {
	if tab.index() < len(d.resumeHitCounts) {
		return d.resumeHitCounts[tab.index()]
	}
	return 0
}

// importProfileOptionEqual is Rust's derived PartialEq for
// ImportProfileOption, where an empty and an absent session list are the
// same Vec.
// Only identity and checkout determine whether a scanned row is on Import.
func importProfileMembershipEqual(left, right *ImportProfileOption) bool {
	if left.HarnessKind != right.HarnessKind {
		return len(left.Sessions) == 0 && len(right.Sessions) == 0
	}
	return slices.EqualFunc(left.Sessions, right.Sessions, func(a, b ImportSessionOption) bool { return a.NativeSessionID == b.NativeSessionID && a.Cwd == b.Cwd })
}

func importProfileOptionEqual(left, right *ImportProfileOption) bool {
	if left.ProfileID != right.ProfileID || left.HarnessKind != right.HarnessKind {
		return false
	}
	if left.scanState() != right.scanState() {
		return false
	}
	return slices.EqualFunc(left.Sessions, right.Sessions, func(a, b ImportSessionOption) bool {
		return reflect.DeepEqual(a, b)
	})
}

// wikiRowsEqual is Rust's derived PartialEq over a page of search rows.
func wikiRowsEqual(left, right []client.WikiRow) bool {
	return slices.EqualFunc(left, right, func(a, b client.WikiRow) bool {
		return reflect.DeepEqual(a, b)
	})
}

// resumeStrLines is Rust's `str::lines`: split on `\n`, drop one `\r` before
// each, and no final empty line for a trailing newline.
func resumeStrLines(text string) []string {
	if text == "" {
		return nil
	}
	lines := strings.Split(strings.TrimSuffix(text, "\n"), "\n")
	for index, line := range lines {
		lines[index] = strings.TrimSuffix(line, "\r")
	}
	return lines
}

// resumePathComponents is a path's components as Rust's `Path::components`
// yields them: the root, then the normal parts, with empty and `.` parts
// dropped except a leading `.`.
func resumePathComponents(path string) []string {
	path = filepath.ToSlash(path)
	var parts []string
	if strings.HasPrefix(path, "/") {
		parts = append(parts, "/")
	}
	for index, part := range strings.Split(path, "/") {
		if part == "" || (part == "." && index > 0) {
			continue
		}
		parts = append(parts, part)
	}
	return parts
}

// resumeJoinComponents is Rust's collecting components into a PathBuf.
func resumeJoinComponents(parts []string) string {
	separator := string(filepath.Separator)
	if len(parts) > 0 && parts[0] == "/" {
		return separator + strings.Join(parts[1:], separator)
	}
	return strings.Join(parts, separator)
}

// resumePathStartsWith is Rust's `Path::starts_with`: whether base is a
// component prefix of path.
func resumePathStartsWith(path, base string) bool {
	return core.PathStartsWith(path, base)
}
