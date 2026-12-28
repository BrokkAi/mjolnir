// Port of mj-chat/src/chat/transcript.rs.

// The projected conversation: entries built from the controller's logical
// session, the render cache and collapse rules behind them, the scrollable
// viewport, and the rows every surface draws.
//
// Rust re-exports mj_client::transcript::* and the mj_transcript text helpers
// here; the Go port names them through their own packages (client.X,
// transcript.X, core.ToolStatusOf).

package chat

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math"
	"slices"
	"sort"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	tea "charm.land/bubbletea/v2"
	uv "github.com/charmbracelet/ultraviolet"

	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"github.com/BrokkAi/mjolnir/go/internal/wiretypes"
)

// TailSeedItems is mj_client::transcript::TAIL_SEED_ITEMS, which Rust
// re-exports from this module.
const TailSeedItems = client.TailSeedItems

// TranscriptViewport is the rows a viewport shows, with both the anchor to
// persist and the concrete position the rows start at.
type TranscriptViewport struct {
	rows []Line
	// anchor is the anchor to store: Bottom whenever these rows reach the
	// newest row.
	anchor TranscriptAnchor
	// top is the entry and row the first visible row came from.
	top AnchorRow
}

type EntryVisual struct {
	glyph       string
	label       string
	headerStyle Style
	bodyStyle   Style
	railStyle   Style
}

type CachedEntry struct {
	lines      []Line
	disclosure *RowTrack
	tools      []toolRowRange
	groupTrack RowTrack
}

type toolRowRange struct {
	// Content begins at the compact summary or the expanded call's full title.
	start, contentStart, end int
	startSeq                 uint64
	toggle                   bool
}

// TranscriptScrollbarState is the primary transcript scrollbar. Its geometry
// is rebuilt after every draw.
//
// A held thumb keeps the scale it was grabbed on: until it is released, no
// draw replaces estimates and only the pointer changes scroll. No transcript
// update can therefore move the thumb under the pointer. The scale names the
// entries that were drawn, so the pointer looks an entry up among the current
// ones when it needs it (see scrollbarEntryFrom).
type TranscriptScrollbarState struct {
	pointer ScrollbarDrag
	// layout is what the estimates were measured for.
	layout textEstimateLayout
	// estimates is the scale: the entries last measured and the rows of each.
	estimates []scrollbarEntryRows
	// estimatesRows is the row cache's rowsVersion that estimates describe.
	estimatesRows uint64
	// current is where the transcript has each entry at currentRevision, to
	// find the estimates' entries again after a change.
	current         map[scrollbarEntryIdentity]int
	currentRevision uint64
	// scroll is the rows above the thumb.
	scroll int
	// textEstimates are text-based row estimates for entries not yet drawn,
	// one per entry in entry order, each with what it was made from. They
	// outlive transcript updates, so an update measures only the entries it
	// changed. A different layout drops them all.
	textEstimates []transcriptTextEstimate
	// spareEstimates is the buffer the next draw writes its estimates into.
	// It holds nothing.
	spareEstimates []transcriptTextEstimate
	// userMessages are the messages the user wrote, in content order. They
	// are rebuilt and frozen with estimates, and name its elements.
	userMessages []UserMessageRow
	// marks are the user-message marks drawn on the latest geometry.
	marks []UserMessageMark
}

// scrollbarEntryRows is one element of TranscriptScrollbarState.estimates.
type scrollbarEntryRows struct {
	identity scrollbarEntryIdentity
	// start is the entry's first row on the scale, where the entry before it
	// ends.
	start int
	rows  int
}

// scrollbarEntryIdentity finds an entry again after others were added or
// removed. Entries can share a StartSeq, so it has the entry's own ID too.
type scrollbarEntryIdentity struct {
	startSeq uint64
	id       string
}

func scrollbarIdentityOf(entry *core.ChatEntry) scrollbarEntryIdentity {
	return scrollbarEntryIdentity{startSeq: entry.StartSeq, id: entryID(entry)}
}

// entryID tells an entry from others at its position: its item's stable ID, or
// the ID that this view gave a row of its own. A message's MessageID is also its
// item's stable ID (core.TranscriptItem.Validate).
func entryID(entry *core.ChatEntry) string {
	switch {
	case entry.StableID != nil:
		return *entry.StableID
	case entry.MessageID != nil:
		return *entry.MessageID
	}
	return ""
}

// viewRowIDPrefix starts the ID of a row that this view adds to the entries: a
// receipt or a /help row. No transcript item has such an ID. View rows are drawn
// after the items at their position, so their IDs continue in drawn order:
// /help rows, then receipts, each oldest first.
const viewRowIDPrefix = "local-"

func isViewRowID(id string) bool { return strings.HasPrefix(id, viewRowIDPrefix) }

// transcriptTextEstimate is one element of
// TranscriptScrollbarState.textEstimates: an entry's estimated rows and what
// they were worked out from. The zero value holds no estimate.
type transcriptTextEstimate struct {
	known       bool
	startSeq    uint64
	fingerprint uint64
	role        core.ChatRole
	text        string
	plan        []core.PlanLine
	source      *core.TranscriptItem
	diffstats   []string
	rows        int
}

// estimates reports whether the estimate was made from entry as it is now.
//
// A changed transcript item is published at a new address, and a live update
// raises the entry's revision, which the fingerprint covers. Local
// submissions have neither and can share a StartSeq with other entries, so
// what they show is compared too. Diffstats arrive on their own later.
// Slices are compared by content; an update replaces them, never edits them.
func (e *transcriptTextEstimate) estimates(entry *core.ChatEntry, fingerprint uint64) bool {
	return e.known && e.fingerprint == fingerprint && e.role == entry.Role &&
		e.source == entry.Source.Item && e.text == entry.Text &&
		slices.Equal(e.plan, entry.Plan) && slices.Equal(e.diffstats, entry.ToolDiffstats)
}

// textEstimateLayout is everything besides an entry that its row estimate
// depends on.
type textEstimateLayout struct {
	width    int
	mode     client.TranscriptRenderMode
	tools    ToolDisplay
	ascii    bool
	language l10n.Localizer
}

// UserMessageRow is a message the user wrote, as an index into the scrollbar's
// estimates, and its estimated first content row.
type UserMessageRow struct {
	entry int
	row   int
}

// UserMessageMark is a user-message mark on the scrollbar track. A click on
// it opens entry, an index into the scrollbar's estimates.
type UserMessageMark struct {
	trackRow int
	entry    int
}

// userMessageMarks lays out user-message marks on a scrollbar.
//
// There are no marks when all the content fits, and none under the thumb,
// because those messages are already on screen. Marks on adjacent or equal
// track rows merge into one mark for the oldest message of the run, so
// closely spaced messages cannot fill the track. The thumb ends a run.
func userMessageMarks(geometry ScrollbarGeometry, contentLength int, messages []UserMessageRow) []UserMessageMark {
	var marks []UserMessageMark
	if geometry.MaxScroll == 0 {
		return marks
	}
	thumbTop, thumbBottom := geometry.Thumb.Min.Y, geometry.Thumb.Max.Y
	runEnd, inRun := 0, false
	for _, message := range messages {
		trackRow := ScrollbarMarkRow(geometry, contentLength, message.row)
		if trackRow >= thumbTop && trackRow < thumbBottom {
			continue
		}
		joinsRun := inRun && trackRow <= runEnd+1
		runEnd, inRun = trackRow, true
		if !joinsRun {
			marks = append(marks, UserMessageMark{trackRow: trackRow, entry: message.entry})
		}
	}
	return marks
}

func defaultTranscriptScrollbarState() TranscriptScrollbarState {
	return TranscriptScrollbarState{}
}

func (s *TranscriptScrollbarState) clearGeometry() {
	s.pointer.Clear()
	s.marks = nil
}

func (s *TranscriptScrollbarState) clear() {
	s.clearGeometry()
	s.layout = textEstimateLayout{}
	s.estimates = nil
	s.current = nil
	s.scroll = 0
	s.textEstimates = nil
	s.spareEstimates = nil
	s.userMessages = nil
}

// ToolDisplay is how the Rich transcript draws tool calls, from Settings ›
// Advanced.
type ToolDisplay struct {
	Layout core.ToolOutput
	// OutputLines is the output rows each inline call shows.
	OutputLines int
}

func ToolDisplayFromConfig(advanced *core.AdvancedConfig) ToolDisplay {
	return ToolDisplay{Layout: advanced.ToolOutput, OutputLines: advanced.ToolOutputLines}
}

// view is how an entry this layout leaves on its own draws its call.
func (d ToolDisplay) view() ToolView {
	if d.Layout == core.ToolOutputInline {
		return ToolViewInline{OutputLines: d.OutputLines}
	}
	return ToolViewSummary{}
}

func DefaultToolDisplay() ToolDisplay {
	advanced := core.DefaultAdvancedConfig()
	return ToolDisplayFromConfig(&advanced)
}

// HydratedToolDetail is the full body of a trimmed tool call: loading, the
// full entry, or why it is unavailable.
//
//sumtype:decl
type HydratedToolDetail interface{ isHydratedToolDetail() }

type HydratedToolDetailLoading struct{}

type HydratedToolDetailFull struct{ Entry *core.ChatEntry }

type HydratedToolDetailUnavailable struct{ Reason string }

func (HydratedToolDetailLoading) isHydratedToolDetail()     {}
func (HydratedToolDetailFull) isHydratedToolDetail()        {}
func (HydratedToolDetailUnavailable) isHydratedToolDetail() {}

// ToolDetailRevision is Rust's (i64, Option<u64>): the stored item's
// last_changed_at_ms and latest_content_event_ordinal. It is comparable, so
// revisions compare by value as the Rust tuple does.
type ToolDetailRevision struct {
	LastChangedAtMs              int64
	LatestContentEventOrdinal    uint64
	HasLatestContentEventOrdinal bool
}

func entryToolDetailRevision(entry *core.ChatEntry) (ToolDetailRevision, bool) {
	item := entry.Source.Item
	if item == nil {
		return ToolDetailRevision{}, false
	}
	revision := ToolDetailRevision{LastChangedAtMs: item.LastChangedAtMs}
	if item.LatestContentEventOrdinal != nil {
		revision.LatestContentEventOrdinal = *item.LatestContentEventOrdinal
		revision.HasLatestContentEventOrdinal = true
	}
	return revision, true
}

// transcriptRowSurface is what a draw decides about the rows. The theme and
// symbols are in force only during a draw, so input handled between draws
// uses those of the last one, as it does the width.
type transcriptRowSurface struct {
	width   int
	theme   core.UiTheme
	symbols core.SymbolSet
}

func currentRowSurface(width int) transcriptRowSurface {
	symbols := core.SymbolSetUnicode
	if ASCII() {
		symbols = core.SymbolSetAscii
	}
	return transcriptRowSurface{width: width, theme: Current(), symbols: symbols}
}

// transcriptRowInputs is everything the cached rows are drawn from, apart
// from the open disclosures and tool bodies. Any difference redraws them.
type transcriptRowInputs struct {
	transcriptRowSurface
	// revision is the revision of the entries.
	revision uint64
	// localDay is the local day: a timestamp shows its date only on another
	// day.
	localDay         chatLocalDay
	language         l10n.Localizer
	mode             client.TranscriptRenderMode
	tools            ToolDisplay
	unfoldToolGroups bool
}

// transcriptGroupingInputs is what decides which tools are collapsed
// together, apart from the opened ones. The other row inputs change only how
// a group is drawn.
type transcriptGroupingInputs struct {
	revision uint64
	mode     client.TranscriptRenderMode
	layout   core.ToolOutput
}

func (i transcriptRowInputs) grouping() transcriptGroupingInputs {
	return transcriptGroupingInputs{revision: i.revision, mode: i.mode, layout: i.tools.Layout}
}

type TranscriptRenderCache struct {
	transcriptRowInputs
	expandedToolGroups  map[uint64]struct{}
	expandedToolCalls   map[uint64]struct{}
	expandedDisclosures map[TranscriptDisclosureId]struct{}
	// entries and collapse have one element per entry of that revision.
	entries       []*CachedEntry
	collapse      []client.EntryCollapse
	streakWindows map[int]streakWindow
	// rowsVersion changes whenever cached rows are drawn or dropped.
	rowsVersion uint64
	// hydratedToolDetails: the active conversation owns these bodies and
	// drops them on a session switch.
	hydratedToolDetails map[string]hydratedToolDetailState
}

// chatLocalDay is a day of the local calendar (chrono's NaiveDate of
// Local::now()).
type chatLocalDay struct {
	year  int
	month time.Month
	day   int
}

// dayOf is the calendar day of t in its own zone.
func dayOf(t time.Time) chatLocalDay {
	year, month, day := t.Date()
	return chatLocalDay{year, month, day}
}

// chatLocalToday is today's date in the local zone.
func chatLocalToday() chatLocalDay { return dayOf(time.Now().Local()) }

// hydratedToolDetailState is a value of
// TranscriptRenderCache.hydratedToolDetails, Rust's
// (ToolDetailRevision, HydratedToolDetail).
type hydratedToolDetailState struct {
	revision ToolDetailRevision
	detail   HydratedToolDetail
}

// TranscriptClickTarget is a frame-local target for toggling a tool or
// transcript disclosure. The target is rebuilt with the rows so a click can never
// address a call that moved after scrolling or wrapping.
type TranscriptClickTarget struct {
	GroupToggle bool
	Rect        uv.Rectangle
	StartSeq    uint64
	// Disclosure is nil for a tool target (Rust's None).
	Disclosure TranscriptDisclosureId
}

// TranscriptLinkFrame is where one transcript frame drew its rows. A link
// click is resolved against this frame's rows, the same way tool click
// targets are.
type TranscriptLinkFrame struct {
	inner       uv.Rectangle
	top         AnchorRow
	visibleRows int
}

// TranscriptSnapshot is a read-only copy of the projected conversation that
// can be rendered by surfaces other than the interactive chat view.
type TranscriptSnapshot struct {
	entries           *client.EntryList
	latestSeq         uint64
	lastCompactionSeq uint64
	renderCache       TranscriptRenderCache
}

func TranscriptSnapshotFromEntries(entries []core.ChatEntry) *TranscriptSnapshot {
	var latestSeq uint64
	if len(entries) > 0 {
		latestSeq = entries[len(entries)-1].Seq
	}
	return TranscriptSnapshotFromEntriesAt(entries, latestSeq)
}

func TranscriptSnapshotFromEntriesAt(entries []core.ChatEntry, latestSeq uint64) *TranscriptSnapshot {
	return &TranscriptSnapshot{
		entries:     client.NewEntryList(entries),
		latestSeq:   latestSeq,
		renderCache: defaultTranscriptRenderCache(),
	}
}

// TranscriptSnapshotFromMaterialized renders the controller's durable
// logical-session projection. Relay ordinals remain the public cursor: an
// item's first ordinal is its stable browser identity, and its update cursor
// is the latest ordinal the projection records for it (see
// client.ItemUpdateOrdinal), so a delta carries the entries that changed
// rather than the whole window.
func TranscriptSnapshotFromMaterialized(session *core.MaterializedSession) *TranscriptSnapshot {
	return TranscriptSnapshotFromMaterializedWithDiffstats(session, map[string][]string{})
}

// TranscriptSnapshotFromMaterializedWithDiffstats renders a materialized
// session with exact diffstats computed by the caller's background
// projection. Missing entries deliberately fall back to path-only labels;
// rendering never performs the expensive diff.
func TranscriptSnapshotFromMaterializedWithDiffstats(session *core.MaterializedSession, diffstats map[string][]string) *TranscriptSnapshot {
	entries := client.MaterializedChatEntriesWithDiffstats(session, diffstats)
	return TranscriptSnapshotFromEntriesAt(entries, session.AppliedEventOrdinal)
}

func (s *TranscriptSnapshot) HasAssistantMessages() bool {
	for _, entry := range s.entries.All() {
		if entry.Role == core.ChatRoleAgent && strings.TrimSpace(entry.Text) != "" {
			return true
		}
	}
	return false
}

// TranscriptSnapshotFromMaterializedReusing reuses conversion of unchanged
// stored items during background preparation.
func TranscriptSnapshotFromMaterializedReusing(session *core.MaterializedSession, diffstats map[string][]string, previous *client.EntryList, previousDiffstats map[string][]string) *TranscriptSnapshot {
	entries := make([]core.ChatEntry, 0, len(session.Transcript))
	for index, item := range session.Transcript {
		exact, hasExact := diffstats[item.StableID]
		previousExact, hasPreviousExact := previousDiffstats[item.StableID]
		sameExact := hasExact == hasPreviousExact && slices.Equal(exact, previousExact)
		if previous != nil && index < previous.Len() {
			entry := previous.At(index)
			if (entry.Source.Is(item) || (entry.Source.Item != nil && wiretypes.TranscriptItemEqual(entry.Source.Item, item))) && sameExact {
				entry.Seq = client.ItemUpdateOrdinal(item, session.AppliedEventOrdinal)
				entry.Source = core.TranscriptSource{Item: item}
				entries = append(entries, entry)
				continue
			}
		}
		var exactDiffstats *[]string
		if hasExact {
			exactDiffstats = &exact
		}
		entries = append(entries, client.MaterializedChatEntryWithDiffstats(item, session.AppliedEventOrdinal, exactDiffstats))
	}
	client.ApplyEntryListRules(entries, session.PendingElicitations)
	return TranscriptSnapshotFromEntriesAt(entries, session.AppliedEventOrdinal)
}

func (s *TranscriptSnapshot) ConvertedEntries() *client.EntryList {
	return s.entries
}

// RichTailScrolled is the last maximumLines non-empty rows, skipping scroll
// rows above the live tail. Renders only the entries the window touches.
// Returns the rows and the scroll actually applied, clamped to the history
// available.
func (s *TranscriptSnapshot) RichTailScrolled(width int, maximumLines int, scroll int, tools ToolDisplay) ([]Line, int) {
	prepareRenderCache(
		s.entries,
		&s.renderCache,
		currentRowSurface(width),
		client.TranscriptRenderModeRich,
		tools,
		true,
		nil, nil,
		map[TranscriptDisclosureId]struct{}{},
	)
	wanted := transcriptSaturatingAdd(maximumLines, scroll)
	// collected holds the rows newest first; it is reversed at the end, as
	// Rust pushes each row onto the front of a deque.
	var collected []Line
entries:
	for index := s.entries.Len() - 1; index >= 0; index = s.renderCache.step(s.entries, index, -1) {
		lines := cachedEntryLines(s.entries, &s.renderCache, index)
		for row := len(lines) - 1; row >= 0; row-- {
			if lineIsEmpty(lines[row]) {
				continue
			}
			if len(collected) >= wanted {
				break entries
			}
			collected = append(collected, lines[row])
		}
	}
	slices.Reverse(collected)
	applied := min(scroll, max(len(collected)-maximumLines, 0))
	end := len(collected) - applied
	start := max(end-maximumLines, 0)
	return slices.Clone(collected[start:end]), applied
}

func (s *TranscriptSnapshot) BrowserTranscript(afterSeq *uint64) client.WebBrowserTranscript {
	return client.BrowserTranscript(s.entries.Range(0, s.entries.Len()), s.latestSeq, s.lastCompactionSeq, afterSeq)
}

func (s *TranscriptSnapshot) BrowserTail(maximumLines int) []string {
	var lines []string
	for _, entry := range s.BrowserTranscript(nil).Entries {
		for index, line := range entry.Lines {
			line = strings.TrimSpace(line)
			if line == "" {
				continue
			}
			if index == 0 {
				line = entry.Label + ": " + line
			}
			lines = append(lines, line)
		}
	}
	start := max(len(lines)-maximumLines, 0)
	return lines[start:]
}

// TranscriptAnchor is where the transcript viewport is pinned. Anchoring to
// an entry rather than an absolute row keeps the view stable while the agent
// appends new rows below, and lets the renderer touch only the entries the
// viewport covers. Every variant is comparable, so anchors compare with ==.
//
//sumtype:decl
type TranscriptAnchor interface{ isTranscriptAnchor() }

// TranscriptAnchorBottom follows the newest rows.
type TranscriptAnchorBottom struct{}

// TranscriptAnchorRow: the top visible row is Row rows into Entry.
type TranscriptAnchorRow struct {
	Entry int
	Row   int
}

// TranscriptAnchorRestoring keeps the saved position until its entry is
// available, including across draws or another detach while the history is
// still loading.
type TranscriptAnchorRestoring struct{ Position TranscriptPosition }

func (TranscriptAnchorBottom) isTranscriptAnchor()    {}
func (TranscriptAnchorRow) isTranscriptAnchor()       {}
func (TranscriptAnchorRestoring) isTranscriptAnchor() {}

// anchorIsBottom is `anchor == TranscriptAnchor::Bottom`.
func anchorIsBottom(anchor TranscriptAnchor) bool {
	_, bottom := anchor.(TranscriptAnchorBottom)
	return bottom
}

// TranscriptPosition is a session-local transcript position, retained when
// its view is replaced. It serializes as its SavedTranscriptAnchor (a serde
// newtype struct).
type TranscriptPosition struct{ anchor SavedTranscriptAnchor }

// TranscriptPositionAtStableID starts an opening view at a materialized
// transcript item. Resolution can wait for the older prefix to finish
// loading.
func TranscriptPositionAtStableID(stableID string) TranscriptPosition {
	return TranscriptPosition{anchor: SavedTranscriptAnchor{
		Kind:        SavedTranscriptAnchorEntry,
		StableID:    stableID,
		HasStableID: true,
	}}
}

func (p TranscriptPosition) MarshalJSON() ([]byte, error) {
	return p.anchor.MarshalJSON()
}

func (p *TranscriptPosition) UnmarshalJSON(data []byte) error {
	return p.anchor.UnmarshalJSON(data)
}

// SavedTranscriptAnchorKind names the variants of SavedTranscriptAnchor.
type SavedTranscriptAnchorKind int

const (
	SavedTranscriptAnchorBottom SavedTranscriptAnchorKind = iota
	// SavedTranscriptAnchorRow: previous builds wrote entry indexes into
	// terminal upgrade handoffs.
	SavedTranscriptAnchorRow
	// SavedTranscriptAnchorEntry is durable entry identity, independent of
	// how much history is loaded.
	SavedTranscriptAnchorEntry
)

// SavedTranscriptAnchor is serde's externally tagged enum, as one comparable
// struct with a kind: "Bottom", {"Row":{"entry":..,"row":..}}, or
// {"Entry":{"start_seq":..,"stable_id":..,"row":..,"revealed_through":..}}.
// The zero value is Bottom.
type SavedTranscriptAnchor struct {
	Kind SavedTranscriptAnchorKind
	// Entry is the entry index of a Row anchor.
	Entry int
	// Row is the row into the entry, for Row and Entry anchors.
	Row int
	// StartSeq, StableID and RevealedThrough belong to Entry. An opening
	// reveal follows new content, but keeps its visible row when the
	// conversation has not changed since the last draw (RevealedThrough).
	StartSeq           uint64
	StableID           string
	HasStableID        bool
	RevealedThrough    uint64
	HasRevealedThrough bool
}

// transcriptMarshalJSON encodes v as serde_json does: compact, without
// encoding/json's HTML escaping.
func transcriptMarshalJSON(v any) ([]byte, error) {
	var buffer bytes.Buffer
	encoder := json.NewEncoder(&buffer)
	encoder.SetEscapeHTML(false)
	if err := encoder.Encode(v); err != nil {
		return nil, err
	}
	return bytes.TrimSuffix(buffer.Bytes(), []byte("\n")), nil
}

// savedTranscriptAnchorVariants is serde's expected-variant list.
const savedTranscriptAnchorVariants = "expected one of `Bottom`, `Row`, `Entry`"

func (a SavedTranscriptAnchor) MarshalJSON() ([]byte, error) {
	switch a.Kind {
	case SavedTranscriptAnchorRow:
		return transcriptMarshalJSON(map[string]any{"Row": struct {
			Entry int `json:"entry"`
			Row   int `json:"row"`
		}{a.Entry, a.Row}})
	case SavedTranscriptAnchorEntry:
		var stableID *string
		if a.HasStableID {
			stableID = &a.StableID
		}
		var revealedThrough *uint64
		if a.HasRevealedThrough {
			revealedThrough = &a.RevealedThrough
		}
		return transcriptMarshalJSON(map[string]any{"Entry": struct {
			StartSeq        uint64  `json:"start_seq"`
			StableID        *string `json:"stable_id,omitempty"`
			Row             int     `json:"row"`
			RevealedThrough *uint64 `json:"revealed_through,omitempty"`
		}{a.StartSeq, stableID, a.Row, revealedThrough}})
	default:
		return []byte(`"Bottom"`), nil
	}
}

// UnmarshalJSON accepts what serde's derived Deserialize accepts: the unit
// variant as a string or as {"Bottom":null}, and the struct variants as a
// single-key object holding a map or a sequence of their fields. Unknown
// fields are ignored.
func (a *SavedTranscriptAnchor) UnmarshalJSON(data []byte) error {
	var name string
	if err := json.Unmarshal(data, &name); err == nil {
		switch name {
		case "Bottom":
			*a = SavedTranscriptAnchor{}
			return nil
		case "Row", "Entry":
			return errors.New("invalid type: unit variant, expected struct variant")
		default:
			return fmt.Errorf("unknown variant `%s`, %s", name, savedTranscriptAnchorVariants)
		}
	}
	var outer map[string]json.RawMessage
	if err := json.Unmarshal(data, &outer); err != nil {
		return errors.New("invalid type, expected enum SavedTranscriptAnchor")
	}
	if len(outer) != 1 {
		return errors.New("invalid length, expected map with a single key")
	}
	for name, body := range outer {
		switch name {
		case "Bottom":
			if strings.TrimSpace(string(body)) != "null" {
				return errors.New("invalid type, expected unit variant SavedTranscriptAnchor::Bottom")
			}
			*a = SavedTranscriptAnchor{}
			return nil
		case "Row":
			return a.decodeRow(body)
		case "Entry":
			return a.decodeEntry(body)
		default:
			return fmt.Errorf("unknown variant `%s`, %s", name, savedTranscriptAnchorVariants)
		}
	}
	return nil
}

// savedAnchorFields decodes a struct variant's body given as a map or as a
// sequence (serde's derived visitors accept both). names lists the fields
// in declaration order; the result maps each present field to its raw value.
func savedAnchorFields(body []byte, names []string) (map[string]json.RawMessage, error) {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(body, &fields); err == nil {
		return fields, nil
	}
	var sequence []json.RawMessage
	if err := json.Unmarshal(body, &sequence); err != nil {
		return nil, errors.New("invalid type, expected a struct variant")
	}
	if len(sequence) > len(names) {
		return nil, fmt.Errorf("invalid length %d, expected fewer elements in array", len(sequence))
	}
	fields = make(map[string]json.RawMessage, len(sequence))
	for index, value := range sequence {
		fields[names[index]] = value
	}
	return fields, nil
}

// savedAnchorUsize decodes a required usize field.
func savedAnchorUsize(fields map[string]json.RawMessage, name string) (int, error) {
	raw, ok := fields[name]
	if !ok {
		return 0, fmt.Errorf("missing field `%s`", name)
	}
	var value uint64
	if err := json.Unmarshal(raw, &value); err != nil {
		return 0, fmt.Errorf("field `%s`: %w", name, err)
	}
	if value > math.MaxInt {
		return 0, fmt.Errorf("field `%s`: invalid value %d, expected usize", name, value)
	}
	return int(value), nil
}

func (a *SavedTranscriptAnchor) decodeRow(body []byte) error {
	fields, err := savedAnchorFields(body, []string{"entry", "row"})
	if err != nil {
		return err
	}
	entry, err := savedAnchorUsize(fields, "entry")
	if err != nil {
		return err
	}
	row, err := savedAnchorUsize(fields, "row")
	if err != nil {
		return err
	}
	*a = SavedTranscriptAnchor{Kind: SavedTranscriptAnchorRow, Entry: entry, Row: row}
	return nil
}

func (a *SavedTranscriptAnchor) decodeEntry(body []byte) error {
	fields, err := savedAnchorFields(body, []string{"start_seq", "stable_id", "row", "revealed_through"})
	if err != nil {
		return err
	}
	decoded := SavedTranscriptAnchor{Kind: SavedTranscriptAnchorEntry}
	raw, ok := fields["start_seq"]
	if !ok {
		return errors.New("missing field `start_seq`")
	}
	if err := json.Unmarshal(raw, &decoded.StartSeq); err != nil {
		return fmt.Errorf("field `start_seq`: %w", err)
	}
	if raw, ok := fields["stable_id"]; ok {
		var stableID *string
		if err := json.Unmarshal(raw, &stableID); err != nil {
			return fmt.Errorf("field `stable_id`: %w", err)
		}
		if stableID != nil {
			decoded.StableID, decoded.HasStableID = *stableID, true
		}
	}
	if decoded.Row, err = savedAnchorUsize(fields, "row"); err != nil {
		return err
	}
	if raw, ok := fields["revealed_through"]; ok {
		var revealedThrough *uint64
		if err := json.Unmarshal(raw, &revealedThrough); err != nil {
			return fmt.Errorf("field `revealed_through`: %w", err)
		}
		if revealedThrough != nil {
			decoded.RevealedThrough, decoded.HasRevealedThrough = *revealedThrough, true
		}
	}
	*a = decoded
	return nil
}

// AnchorRow is a concrete transcript position: row rendered rows into entry.
type AnchorRow struct {
	entry int
	row   int
}

func (a AnchorRow) anchor() TranscriptAnchor {
	return TranscriptAnchorRow{Entry: a.entry, Row: a.row}
}

// less is Rust's derived Ord: by entry, then by row.
func (a AnchorRow) less(other AnchorRow) bool {
	return a.entry < other.entry || (a.entry == other.entry && a.row < other.row)
}

// selectionBaseRow is the content row the frozen base anchor of a transcript
// selection sits at.
//
// Absolute transcript rows would need the rendered row count of every entry
// above the viewport, and those rows only exist once something renders them.
// A selection therefore lives in a drag-local row space whose origin is this
// constant, with enough headroom either side to scroll a long way in both
// directions without the space going negative.
const selectionBaseRow int64 = 1 << 32

// selectionScrollMarginRows is how far past the last visible row a
// scrolled-back transcript claims to reach. The engine only needs more rows
// than the viewport is tall to keep a drag's edge auto-scroll armed; the
// visible band is what clamps the cursor.
const selectionScrollMarginRows = 4_096

// selectionWalkBudget is the rows, or entries, one selection walk may cross
// before the row space is declared untrustworthy. A drag moves a few rows
// per frame; anything at this scale is a jump across history the selection
// cannot describe, and dropping it is cheaper and more honest than rendering
// the deep past to measure it.
const selectionWalkBudget = 20_000

// TranscriptSelectionSpace is the row space a transcript selection is
// measured in.
//
// While no gesture is running the base is re-pinned to the viewport top
// every frame. A gesture freezes it, and each later frame reports its own top
// as the running sum of per-frame deltas — a handful of rows each, all warm
// in the render cache.
type TranscriptSelectionSpace struct {
	// base is the viewport top when the base was pinned; content row
	// selectionBaseRow.
	base AnchorRow
	// offsetRows is the rows the current viewport top sits below base.
	offsetRows int64
	// prevTop is the viewport top the previous frame registered, to walk the
	// delta from.
	prevTop AnchorRow
	// layout is the row layout the space was pinned against.
	layout TranscriptRowLayout
}

// TranscriptRowLayout is what the transcript's rendered rows depend on
// wholesale. Any change moves rows under a frozen selection, so the space is
// re-pinned and the caller drops the selection instead of copying the wrong
// text.
type TranscriptRowLayout struct {
	inputs     transcriptRowInputs
	generation uint64
}

// selectionRow is the content row offset rows from the base of a selection's
// row space.
func selectionRow(offset int64) int {
	row := selectionBaseRow + offset
	if offset > 0 && row < selectionBaseRow {
		row = math.MaxInt64
	}
	if row < 0 {
		return 0
	}
	return int(row)
}

// transcriptSaturatingAdd is usize::saturating_add for the non-negative counts Rust
// keeps in usize.
func transcriptSaturatingAdd(a, b int) int {
	if sum := a + b; sum >= a {
		return sum
	}
	return math.MaxInt
}

// prepareRenderCache drops the cached rows unless they were drawn from these
// entries with these settings on this day. It reads no entry when they were.
func prepareRenderCache(entries *client.EntryList, cache *TranscriptRenderCache, surface transcriptRowSurface, mode client.TranscriptRenderMode, tools ToolDisplay, unfoldToolGroups bool, expandedToolCalls, expandedToolGroups map[uint64]struct{}, expandedDisclosures map[TranscriptDisclosureId]struct{}) {
	inputs := transcriptRowInputs{
		transcriptRowSurface: surface,
		revision:             entries.Revision(),
		localDay:             chatLocalToday(),
		language:             l10n.Current(),
		mode:                 mode,
		tools:                tools,
		unfoldToolGroups:     unfoldToolGroups,
	}
	sameTools := maps.Equal(cache.expandedToolCalls, expandedToolCalls)
	if cache.transcriptRowInputs == inputs &&
		len(cache.entries) == entries.Len() &&
		sameTools && maps.Equal(cache.expandedToolGroups, expandedToolGroups) &&
		maps.Equal(cache.expandedDisclosures, expandedDisclosures) {
		return
	}
	if cache.grouping() != inputs.grouping() || !sameTools {
		cache.collapse = entries.Collapse(mode, tools.Layout, expandedToolCalls)
	}
	cache.transcriptRowInputs = inputs
	cache.expandedToolGroups = maps.Clone(expandedToolGroups)
	cache.expandedToolCalls = maps.Clone(expandedToolCalls)
	cache.expandedDisclosures = maps.Clone(expandedDisclosures)
	cache.entries = make([]*CachedEntry, entries.Len())
	cache.streakWindows = nil
	cache.rowsVersion++
}

// streakWindow describes the visible tool slice of a collapsed streak.
// Numeric fields stay symbol- and locale-independent so estimates and renders
// can share the memoized window safely.
type streakWindow struct {
	thought      int // -1 if absent
	key          uint64
	firstVisible int // -1 if no visible tools
	lastVisible  int // -1 if no visible tools
	hiddenCount  int
	expanded     bool
}

func (w streakWindow) hasToggle() bool {
	return w.expanded || w.hiddenCount > 0
}

func (w streakWindow) toggleLabel() string {
	if w.expanded {
		return ThemeGlyphs().Dropdown + " " + l10n.T("Hide earlier")
	}
	if w.hiddenCount > 0 {
		return ThemeGlyphs().DisclosureClosed + " " + l10n.Count(w.hiddenCount, "%d earlier tool call", "%d earlier tool calls", w.hiddenCount)
	}
	return ""
}

// streakWindow computes and memoizes the visible tool window for the streak
// headed at head. Read-only snapshots unfold every call because they have no
// click targets. Interactive lists keep any explicitly opened call visible as
// newer calls roll in, without breaking chronological order.
func (cache *TranscriptRenderCache) streakWindow(entries *client.EntryList, head int) streakWindow {
	if w, ok := cache.streakWindows[head]; ok {
		return w
	}
	group := entries.CollapsedStreak(head, cache.collapse[head].End)
	w := streakWindow{
		thought:      group.Thought,
		key:          group.Key,
		firstVisible: -1,
		lastVisible:  -1,
	}
	if len(group.Tools) > 0 {
		visibleStart := 0
		cutoff := len(group.Tools) - client.DefaultVisibleToolGroupSize
		if !cache.unfoldToolGroups && cutoff > 0 {
			if _, open := cache.expandedToolGroups[group.Key]; open {
				w.expanded = true
			} else {
				visibleStart = cutoff
				for i := 0; i < cutoff; i++ {
					if _, open := cache.expandedToolCalls[entries.At(group.Tools[i]).StartSeq]; open {
						visibleStart = i
						break
					}
				}
				w.hiddenCount = visibleStart
			}
		}
		w.firstVisible = group.Tools[visibleStart]
		w.lastVisible = group.Tools[len(group.Tools)-1]
	}
	if cache.streakWindows == nil {
		cache.streakWindows = map[int]streakWindow{}
	}
	cache.streakWindows[head] = w
	return w
}

// step moves one entry in direction (+1 or -1), skipping entries known to
// have no rows. A streak's End includes visible calls, so only jump across
// the prefix before the first visible tool. A block of hidden thoughts or
// omitted entries can abut that prefix on either side.
func (cache *TranscriptRenderCache) step(entries *client.EntryList, index, direction int) int {
	index += direction
	for index >= 0 && index < len(cache.collapse) {
		state := cache.collapse[index]
		switch state.Kind {
		case client.EntryCollapseHidden, client.EntryCollapseOmitted:
			if direction > 0 {
				index = cache.collapse[state.Start].End
			} else {
				index = state.Start - 1
			}
		case client.EntryCollapseGroupMember:
			first := cache.streakWindow(entries, state.Head).firstVisible
			if index >= first {
				return index
			}
			if direction > 0 {
				return first
			}
			return state.Head
		default:
			return index
		}
	}
	return index
}

// renderToolListItem appends one tool call's compact row or in-place expanded
// body to c, recording its click range and copy/link tracks.
func renderToolListItem(c *CachedEntry, e *core.ChatEntry, cache *TranscriptRenderCache) {
	width := cache.width
	track := &c.groupTrack
	start := len(c.lines)
	glyph, label, style := toolRowPresentation(e)
	title := entryDisplayParts(e, client.TranscriptRenderModeRich)
	parts := strings.Split(sanitizeTerminalText(title[0]), "\n")
	for _, output := range title[1:] {
		for line := range strings.SplitSeq(output, "\n") {
			parts = append(parts, line)
		}
	}
	if e.EndedAfterInterrupt {
		parts[len(parts)-1] += ThemeGlyphs().FooterSeparator + label
	}
	_, open := cache.expandedToolCalls[e.StartSeq]
	if open {
		glyph = ThemeGlyphs().Dropdown + " " + glyph
		style = style.Add(ModifierBold)
		if when, ok := FormatEventRange(e.RecordedAtMs, e.ToolEndedAtMs); ok {
			parts[0] += ThemeGlyphs().FooterSeparator + when
		}
	}
	appendText := func(text string, style Style) {
		lines, _, copies := wrapStyledLineForCopy(StyledLine(text, style), width, 2)
		c.lines = append(c.lines, lines...)
		track.Copies = append(track.Copies, copies...)
	}
	for idx, part := range parts {
		if idx == 0 {
			appendText(glyph+" "+part, style)
		} else {
			appendText("  "+part, style)
		}
	}
	contentStart := start
	if open {
		contentStart = len(c.lines)
		detail := cache.detailEntry(e, client.EntryCollapse{Kind: client.EntryCollapseExpanded})
		c.lines = append(c.lines, entryBodyRowsInner(detail, width, cache.mode, true, track, contentStart)...)
		if notice := cache.toolNotice(e); notice != "" {
			appendText("  "+core.SanitizeTerminalLine(notice), Muted())
		}
	} else {
		for _, stat := range e.ToolDiffstats {
			appendText("  "+sanitizeTerminalText(stat), Muted())
		}
	}
	c.tools = append(c.tools, toolRowRange{start: start, contentStart: contentStart, end: len(c.lines), startSeq: e.StartSeq})
}

// collapsedStreakHeadLines draws the streak head: the newest thought (if any),
// the optional fold toggle, and the head's own tool call when it is visible.
func collapsedStreakHeadLines(entries *client.EntryList, index int, cache *TranscriptRenderCache) *CachedEntry {
	c := &CachedEntry{}
	width := cache.width
	track := &c.groupTrack
	w := cache.streakWindow(entries, index)
	if w.thought >= 0 {
		thought := entries.At(w.thought)
		c.lines, _ = renderEntryTracking(&thought, width, cache.mode, ToolViewSummary{}, track)
	}
	if w.firstVisible < 0 {
		return c
	}
	if label := w.toggleLabel(); label != "" {
		c.tools = append(c.tools, toolRowRange{start: len(c.lines), end: len(c.lines) + 1, startSeq: w.key, toggle: true})
		c.lines = append(c.lines, TruncateLineToWidth(StyledLine(label, Muted()), width))
		track.Copies = append(track.Copies, rowCopy{})
	}
	if w.firstVisible == index {
		entry := entries.At(index)
		renderToolListItem(c, &entry, cache)
		if w.lastVisible == index {
			c.lines = append(c.lines, emptyRow())
			track.Copies = append(track.Copies, rowCopy{})
		}
	}
	return c
}

// collapsedStreakMemberLines draws one non-head tool call in a streak when it
// sits inside the visible window, or returns empty lines when it is folded.
func collapsedStreakMemberLines(entries *client.EntryList, index int, head int, cache *TranscriptRenderCache) *CachedEntry {
	c := &CachedEntry{}
	w := cache.streakWindow(entries, head)
	if w.firstVisible < 0 || index < w.firstVisible {
		return c
	}
	entry := entries.At(index)
	renderToolListItem(c, &entry, cache)
	if index == w.lastVisible {
		c.lines = append(c.lines, emptyRow())
		c.groupTrack.Copies = append(c.groupTrack.Copies, rowCopy{})
	}
	return c
}

func (cache *TranscriptRenderCache) toolNotice(entry *core.ChatEntry) string {
	switch detail := cache.toolDetail(entry).(type) {
	case HydratedToolDetailLoading:
		return l10n.T("Loading tool details…")
	case HydratedToolDetailUnavailable:
		return l10n.F("Tool details unavailable: %s", detail.Reason)
	default:
		return ""
	}
}

// cachedEntryLines is the rendered rows for one entry, rendering and caching
// it on first use. prepareRenderCache must have run since the last change.
func cachedEntryLines(entries *client.EntryList, cache *TranscriptRenderCache, index int) []Line {
	if cached := cache.entries[index]; cached != nil {
		return cached.lines
	}
	var cached *CachedEntry
	WithTheme(cache.theme, func() {
		WithSymbols(cache.symbols, func() { cached = drawEntry(entries, cache, index) })
	})
	cache.entries[index] = cached
	cache.rowsVersion++
	return cached.lines
}

// drawEntry renders one entry for cachedEntryLines.
func drawEntry(entries *client.EntryList, cache *TranscriptRenderCache, index int) *CachedEntry {
	entry := entries.At(index)
	collapse := cache.collapse[index]
	width := cache.width
	if cache.mode == client.TranscriptRenderModeRich {
		if rows, track, ok := renderDisclosureEntry(&entry, width, cache.expandedDisclosures); ok {
			return &CachedEntry{lines: rows, disclosure: &track}
		}
	}
	detailEntry := cache.detailEntry(&entry, collapse)
	var rows []Line
	var contentStart int
	switch collapse.Kind {
	case client.EntryCollapseNone:
		rows, contentStart = renderEntryTracking(detailEntry, width, cache.mode, cache.tools.view(), nil)
	case client.EntryCollapseHidden, client.EntryCollapseOmitted:
		rows = nil
	case client.EntryCollapseExpanded:
		rows, contentStart = renderEntryTracking(detailEntry, width, cache.mode, ToolViewExpanded{}, nil)
	case client.EntryCollapseSummary:
		return collapsedStreakHeadLines(entries, index, cache)
	case client.EntryCollapseGroupMember:
		return collapsedStreakMemberLines(entries, index, collapse.Head, cache)
	}
	showDetails := cache.mode == client.TranscriptRenderModeRaw || collapse.Kind == client.EntryCollapseExpanded
	if len(rows) > 0 && showDetails {
		if notice := cache.toolNotice(&entry); notice != "" {
			blank := len(rows) - 1
			rows = slices.Insert(rows, blank, WrapStyledLine(
				StyledLine("  "+core.SanitizeTerminalLine(notice), Muted()),
				width,
				2,
			)...)
		}
	}
	cached := &CachedEntry{lines: rows}
	// Only Rich grouped output can fold a standalone call into a streak.
	if entry.Role == core.ChatRoleTool && len(rows) > 0 &&
		cache.mode == client.TranscriptRenderModeRich && cache.tools.Layout == core.ToolOutputGrouped {
		// The trailing blank alone is not tool content.
		if contentStart == len(rows)-1 {
			contentStart = len(rows)
		}
		cached.tools = []toolRowRange{{contentStart: contentStart, end: len(rows), startSeq: entry.StartSeq}}
	}
	return cached
}

func defaultTranscriptRenderCache() TranscriptRenderCache {
	return TranscriptRenderCache{
		transcriptRowInputs: transcriptRowInputs{
			transcriptRowSurface: currentRowSurface(0),
			localDay:             chatLocalToday(),
			mode:                 client.TranscriptRenderModeRich,
			tools:                DefaultToolDisplay(),
		},
		hydratedToolDetails: map[string]hydratedToolDetailState{},
	}
}

// toolDetail is the hydrated detail of a trimmed tool entry at its current
// revision, or nil.
func (c *TranscriptRenderCache) toolDetail(entry *core.ChatEntry) HydratedToolDetail {
	if !entry.ToolDetailTrimmed || entry.StableID == nil {
		return nil
	}
	revision, ok := entryToolDetailRevision(entry)
	if !ok {
		return nil
	}
	state, ok := c.hydratedToolDetails[*entry.StableID]
	if !ok || state.revision != revision {
		return nil
	}
	return state.detail
}

func (c *TranscriptRenderCache) detailEntry(entry *core.ChatEntry, collapse client.EntryCollapse) *core.ChatEntry {
	if c.mode == client.TranscriptRenderModeRaw || collapse.Kind == client.EntryCollapseExpanded {
		if full, ok := c.toolDetail(entry).(HydratedToolDetailFull); ok {
			// The live summary can change independently of the stored detail
			// when a message recipient is renamed.
			if p := entry.ToolPresentation; p != nil && p.MessageRecipients != nil {
				detail := *full.Entry
				detail.ToolSummary = entry.ToolSummary
				return &detail
			}
			return full.Entry
		}
	}
	return entry
}

// clear drops every cached row, for a change that is not among the inputs
// prepareRenderCache compares.
func (c *TranscriptRenderCache) clear() {
	c.entries = nil
	c.streakWindows = nil
	c.rowsVersion++
}

func (s *ChatState) resetToolDetails() {
	s.toolDetailGeneration++
	s.pendingToolDetailRequests = nil
	clear(s.renderCache.hydratedToolDetails)
	clear(s.expandedToolGroups)
	clear(s.expandedToolCalls)
	s.invalidateRenderCache()
}

func (s *ChatState) queueToolDetail(index int, retry bool) {
	entry := s.entries.At(index)
	if !entry.ToolDetailTrimmed {
		return
	}
	revision, ok := entryToolDetailRevision(&entry)
	if entry.StableID == nil || !ok {
		return
	}
	if state := s.renderCache.toolDetail(&entry); state != nil {
		if _, unavailable := state.(HydratedToolDetailUnavailable); !retry || !unavailable {
			return
		}
	}
	if s.renderCache.hydratedToolDetails == nil {
		s.renderCache.hydratedToolDetails = map[string]hydratedToolDetailState{}
	}
	s.renderCache.hydratedToolDetails[*entry.StableID] = hydratedToolDetailState{
		revision: revision,
		detail:   HydratedToolDetailLoading{},
	}
	s.pendingToolDetailRequests = append(s.pendingToolDetailRequests, entry)
	s.invalidateToolDetailRows(index)
}

func (s *ChatState) refreshExpandedToolDetails() {
	if len(s.expandedToolCalls) == 0 {
		return
	}
	for index, entry := range s.entries.All() {
		if _, ok := s.expandedToolCalls[entry.StartSeq]; ok {
			s.queueToolDetail(index, false)
		}
	}
}

// applyToolDetail installs a hydrated tool body: full on success, or err's
// message as why it is unavailable (Rust's Result<Box<ChatEntry>, String>).
func (s *ChatState) applyToolDetail(generation uint64, stableID string, revision ToolDetailRevision, full *core.ChatEntry, err error) {
	if generation != s.toolDetailGeneration {
		return
	}
	index := s.entryIndex(func(entry *core.ChatEntry) bool {
		if entry.StableID == nil || *entry.StableID != stableID {
			return false
		}
		entryRevision, ok := entryToolDetailRevision(entry)
		return ok && entryRevision == revision
	})
	if index < 0 {
		return
	}
	entry := s.entries.At(index)
	if _, loading := s.renderCache.toolDetail(&entry).(HydratedToolDetailLoading); !loading {
		return
	}
	var state HydratedToolDetail
	if err != nil {
		state = HydratedToolDetailUnavailable{Reason: err.Error()}
	} else {
		state = HydratedToolDetailFull{Entry: full}
	}
	s.invalidateToolDetailRows(index)
	s.renderCache.hydratedToolDetails[stableID] = hydratedToolDetailState{revision: revision, detail: state}
}

func (s *ChatState) invalidateToolDetailRows(index int) {
	if index < len(s.renderCache.entries) {
		s.renderCache.entries[index] = nil
		s.renderCache.rowsVersion++
	}
	s.renderCacheGeneration++
}

func (s *ChatState) queueVisibleRawToolDetails(top AnchorRow, visibleRows int) {
	remaining := visibleRows
	skip := top.row
	var requests []int
	for index := top.entry; index < s.entries.Len(); index = s.renderCache.step(s.entries, index, 1) {
		if remaining == 0 {
			break
		}
		rows := cachedEntryLines(s.entries, &s.renderCache, index)
		visible := max(len(rows)-skip, 0)
		if visible > 0 && s.entries.At(index).ToolDetailTrimmed {
			requests = append(requests, index)
		}
		remaining = max(remaining-visible, 0)
		skip = 0
	}
	for _, index := range requests {
		s.queueToolDetail(index, false)
	}
}

// TranscriptPosition is where the reader is, independent of which entries are
// loaded.
func (s *ChatState) TranscriptPosition() TranscriptPosition {
	switch anchor := s.anchor.(type) {
	case TranscriptAnchorRestoring:
		return anchor.Position
	case TranscriptAnchorRow:
		if anchor.Entry >= s.entries.Len() {
			return TranscriptPosition{anchor: SavedTranscriptAnchor{Kind: SavedTranscriptAnchorBottom}}
		}
		entry := s.entries.At(anchor.Entry)
		saved := SavedTranscriptAnchor{
			Kind:     SavedTranscriptAnchorEntry,
			StartSeq: entry.StartSeq,
			Row:      anchor.Row,
		}
		if id := entryID(&entry); id != "" {
			saved.StableID, saved.HasStableID = id, true
		}
		if s.revealedAnchor != nil && s.restsOnOpeningReveal() {
			saved.RevealedThrough, saved.HasRevealedThrough = s.revealedAnchor.newestStartSeq, true
		}
		return TranscriptPosition{anchor: saved}
	default:
		return TranscriptPosition{anchor: SavedTranscriptAnchor{Kind: SavedTranscriptAnchorBottom}}
	}
}

func (s *ChatState) RestoreTranscriptPosition(position TranscriptPosition) {
	// Restoration owns the viewport; a fresh opening reveal would move an
	// explicitly followed tail back to the start of the latest reply.
	s.revealLatestAgentOnDraw = false
	s.revealedAnchor = nil
	s.anchor = TranscriptAnchorRestoring{Position: position}
	s.resolveTranscriptPosition()
}

func (s *ChatState) resolveTranscriptPosition() {
	restoring, ok := s.anchor.(TranscriptAnchorRestoring)
	if !ok {
		return
	}
	position := restoring.Position.anchor
	var anchor TranscriptAnchor
	switch position.Kind {
	case SavedTranscriptAnchorBottom:
		anchor = TranscriptAnchorBottom{}
	case SavedTranscriptAnchorRow:
		if position.Entry < s.entries.Len() {
			anchor = TranscriptAnchorRow{Entry: position.Entry, Row: position.Row}
		}
	case SavedTranscriptAnchorEntry:
		row := position.Row
		index := s.entryIndex(func(entry *core.ChatEntry) bool {
			if position.HasStableID {
				return entryID(entry) == position.StableID
			}
			// Previous builds saved most entries by position alone.
			return entry.StartSeq == position.StartSeq
		})
		if index < 0 && !s.transcriptLoading {
			// The saved entry left the conversation. Go to the start of the
			// next one that remains.
			row = 0
			index = s.entryIndex(position.isBefore)
		}
		if index >= 0 {
			anchor = TranscriptAnchorRow{Entry: index, Row: row}
			if position.HasRevealedThrough {
				s.revealedAnchor = &revealedAnchor{
					replyStartSeq:  position.StartSeq,
					newestStartSeq: position.RevealedThrough,
				}
			}
		}
	}
	if anchor != nil {
		s.anchor = anchor
	} else if !s.transcriptLoading {
		s.anchor = TranscriptAnchorBottom{}
	}
}

// isBefore is whether the saved entry comes before another one in transcript
// order: by position, then items before view rows, then by ID. Item positions
// start at 1 (core.TranscriptItem.Validate), so an item's ID at position 0 is a
// target known only by its ID. It has no place in that order and is before
// nothing. Neither is an opening reveal: the reader did not choose it, so no
// other entry takes its place, and without it the view follows the tail.
func (a SavedTranscriptAnchor) isBefore(entry *core.ChatEntry) bool {
	if a.HasRevealedThrough {
		return false
	}
	id, viewRow := entryID(entry), isViewRowID(a.StableID)
	switch {
	case a.StartSeq == 0 && a.HasStableID && !viewRow:
		return false
	case a.StartSeq != entry.StartSeq || !a.HasStableID:
		return a.StartSeq < entry.StartSeq
	case viewRow != isViewRowID(id):
		return !viewRow
	}
	return a.StableID < id
}

func (s *ChatState) cancelTranscriptPositionRestore() {
	if _, ok := s.anchor.(TranscriptAnchorRestoring); ok {
		s.anchor = TranscriptAnchorBottom{}
	}
}

func (s *ChatState) cancelTranscriptScrollbarPointer() {
	s.transcriptScrollbar.pointer.CancelPointer()
}

// TranscriptScrollbarDragging is whether the host must keep routing
// left-button motion to this chat. The pointer may leave the pane while a
// thumb is held.
func (s *ChatState) TranscriptScrollbarDragging() bool {
	return s.transcriptScrollbar.pointer.IsDragging() && !s.transcriptScrollbarCovered()
}

func (s *ChatState) transcriptScrollbarCovered() bool {
	return s.elicitation == nil && s.configPickerActive()
}

// handleTranscriptScrollbarMouse handles the primary transcript's one-cell
// scrollbar. A drag is kept alive outside the transcript rectangle; the
// dashboard uses TranscriptScrollbarDragging to route those events here.
func (s *ChatState) handleTranscriptScrollbarMouse(mouse tea.MouseMsg) bool {
	if s.transcriptScrollbarCovered() {
		wasDragging := s.transcriptScrollbar.pointer.IsDragging()
		s.transcriptScrollbar.clearGeometry()
		return wasDragging
	}
	if marked, ok := s.transcriptScrollbarMarkAt(mouse); ok {
		// A mark whose message is gone opens nothing.
		if entry, found := s.scrollbarEntryFrom(marked); found == marked {
			s.setAnchor(TranscriptAnchorRow{Entry: entry, Row: 0})
		}
		return true
	}
	switch pointer := s.transcriptScrollbar.pointer.HandleMouse(mouse).(type) {
	case ScrollbarPointerConsumed:
		if s.transcriptScrollbar.pointer.IsDragging() {
			// Taking hold of the thumb is navigation: no automatic reveal
			// may move the view under it.
			s.setAnchor(s.anchor)
		}
		return true
	case ScrollbarPointerScrollTo:
		s.transcriptScrollbar.scroll = pointer.Offset
		s.setTranscriptScrollbarTarget(pointer.Offset)
		return true
	default:
		return false
	}
}

// transcriptScrollbarMarkAt is the message a left click on a user-message
// mark opens. A click starts no drag, so a held mark does not seek the track.
func (s *ChatState) transcriptScrollbarMarkAt(mouse tea.MouseMsg) (int, bool) {
	state := &s.transcriptScrollbar
	click, isClick := mouse.(tea.MouseClickMsg)
	if state.pointer.IsDragging() || !isClick || click.Button != tea.MouseLeft {
		return 0, false
	}
	geometry, ok := state.pointer.Geometry()
	if !ok {
		return 0, false
	}
	position := mouse.Mouse()
	if position.X != geometry.Track.Min.X {
		return 0, false
	}
	for _, mark := range state.marks {
		if mark.trackRow == position.Y {
			return mark.entry, true
		}
	}
	return 0, false
}

func (s *ChatState) setTranscriptScrollbarTarget(targetScroll int) {
	geometry, ok := s.transcriptScrollbar.pointer.Geometry()
	if !ok {
		return
	}
	if targetScroll >= geometry.MaxScroll {
		s.setAnchor(TranscriptAnchorBottom{})
		return
	}
	if s.entries.Len() == 0 {
		s.setAnchor(TranscriptAnchorBottom{})
		return
	}
	estimates := s.transcriptScrollbar.estimates
	// Each entry starts where the one before it ends, so the first to end
	// below the target has the target row.
	target := sort.Search(len(estimates), func(index int) bool {
		return targetScroll < estimates[index].start+estimates[index].rows
	})
	entry, found := s.scrollbarEntryFrom(target)
	switch {
	case found == len(estimates):
		s.setAnchor(TranscriptAnchorBottom{})
	case found == target:
		row := targetScroll - estimates[target].start
		s.setAnchor(TranscriptAnchorRow{Entry: entry, Row: row * s.entryRows(entry) / estimates[target].rows})
	default:
		s.setAnchor(TranscriptAnchorRow{Entry: entry, Row: 0})
	}
}

// scrollbarEntryFrom finds the first element of the scrollbar's estimates, at
// from or after it, whose entry the transcript still shows. It returns the
// entry's current index and the element's, which is len(estimates) when there
// is none. The transcript may have changed since the estimates were made.
func (s *ChatState) scrollbarEntryFrom(from int) (entry int, found int) {
	state := &s.transcriptScrollbar
	s.prepareEntryRows()
	if state.current == nil || state.currentRevision != s.entries.Revision() {
		state.current = make(map[scrollbarEntryIdentity]int, s.entries.Len())
		for index, entry := range s.entries.All() {
			identity := scrollbarIdentityOf(&entry)
			if _, taken := state.current[identity]; !taken {
				state.current[identity] = index
			}
		}
		state.currentRevision = s.entries.Revision()
	}
	for found = from; found < len(state.estimates); found++ {
		index, ok := state.current[state.estimates[found].identity]
		if ok && (found == from || state.estimates[found].rows > 0) && s.entryRows(index) > 0 {
			return index, found
		}
	}
	return 0, len(state.estimates)
}

func (s *ChatState) prepareTranscriptScrollbarMetrics(width int) {
	state := &s.transcriptScrollbar
	if layout := (textEstimateLayout{width: width, mode: s.renderMode, tools: s.toolDisplay, ascii: ASCII(), language: l10n.Current()}); state.layout != layout {
		state.clearGeometry()
		state.estimates = nil
		state.textEstimates = nil
		state.layout = layout
	}
	if state.pointer.IsDragging() ||
		state.estimates != nil && state.estimatesRows == s.renderCache.rowsVersion {
		return
	}
	state.estimatesRows = s.renderCache.rowsVersion
	// Entries and their old estimates are both in StartSeq order, so one pass
	// pairs them after the window slides or rows come and go. A wrong pair
	// among equal StartSeqs fails estimates() and is measured again.
	previous := state.textEstimates
	next := 0
	textEstimates := slices.Grow(state.spareEstimates, s.entries.Len())[:s.entries.Len()]
	state.estimates = state.estimates[:0]
	state.userMessages = state.userMessages[:0]
	row := 0
	toolView := s.toolDisplay.view()
	for index, entry := range s.entries.All() {
		for next < len(previous) && previous[next].startSeq < entry.StartSeq {
			next++
		}
		estimate := &textEstimates[index]
		if next < len(previous) && previous[next].startSeq == entry.StartSeq {
			*estimate = previous[next]
			next++
		}
		estimate.startSeq = entry.StartSeq
		var rows int
		collapse := s.renderCache.collapse[index]
		if collapse.Kind == client.EntryCollapseHidden || collapse.Kind == client.EntryCollapseOmitted {
			rows = 0
		} else if index < len(s.renderCache.entries) &&
			s.renderCache.entries[index] != nil {
			rows = len(s.renderCache.entries[index].lines)
		} else if collapse.Kind == client.EntryCollapseSummary {
			w := s.renderCache.streakWindow(s.entries, index)
			if w.thought >= 0 {
				thought := s.entries.At(w.thought)
				rows += estimatedEntryRows(&thought, width, s.renderMode, toolView)
			}
			if w.hasToggle() {
				rows++
			}
			if w.firstVisible == index {
				if _, open := s.expandedToolCalls[entry.StartSeq]; open {
					rows += estimatedEntryRows(&entry, width, s.renderMode, ToolViewExpanded{})
				} else {
					rows += 1 + len(entry.ToolDiffstats)
				}
				if w.lastVisible == index {
					rows++
				}
			}
		} else if collapse.Kind == client.EntryCollapseGroupMember {
			w := s.renderCache.streakWindow(s.entries, collapse.Head)
			if w.firstVisible >= 0 && index >= w.firstVisible {
				if _, open := s.expandedToolCalls[entry.StartSeq]; open {
					rows = estimatedEntryRows(&entry, width, s.renderMode, ToolViewExpanded{})
				} else {
					rows = 1 + len(entry.ToolDiffstats)
				}
				if index == w.lastVisible {
					rows++
				}
			}
		} else {
			if fingerprint := client.EntryRenderFingerprint(&entry); !estimate.estimates(&entry, fingerprint) {
				*estimate = transcriptTextEstimate{
					known: true, startSeq: entry.StartSeq, fingerprint: fingerprint,
					role: entry.Role, text: entry.Text, plan: entry.Plan,
					source: entry.Source.Item, diffstats: entry.ToolDiffstats,
					rows: estimatedEntryRows(&entry, width, s.renderMode, toolView),
				}
			}
			rows = estimate.rows
		}
		state.estimates = append(state.estimates, scrollbarEntryRows{identity: scrollbarIdentityOf(&entry), start: row, rows: rows})
		if rows > 0 && entry.IsUserAuthored() {
			state.userMessages = append(state.userMessages, UserMessageRow{entry: index, row: row})
		}
		row = transcriptSaturatingAdd(row, rows)
	}
	clear(previous)
	state.textEstimates, state.spareEstimates = textEstimates, previous[:0]
}

func (s *ChatState) transcriptScrollbarOffset(top AnchorRow, anchor TranscriptAnchor) int {
	if anchorIsBottom(anchor) {
		return math.MaxInt
	}
	var estimate scrollbarEntryRows
	if top.entry < len(s.transcriptScrollbar.estimates) {
		estimate = s.transcriptScrollbar.estimates[top.entry]
	}
	actual := estimate.rows
	if top.entry < len(s.renderCache.entries) && s.renderCache.entries[top.entry] != nil {
		actual = len(s.renderCache.entries[top.entry].lines)
	}
	return transcriptSaturatingAdd(estimate.start, top.row*estimate.rows/max(actual, 1))
}

func (s *ChatState) updateTranscriptScrollbar(track uv.Rectangle, width int, viewportRows int, top AnchorRow, anchor TranscriptAnchor) (ScrollbarGeometry, bool) {
	if track.Dx() == 0 || track.Dy() == 0 || s.transcriptScrollbarCovered() {
		s.transcriptScrollbar.clearGeometry()
		return ScrollbarGeometry{}, false
	}
	if geometry, ok := s.transcriptScrollbar.pointer.Geometry(); !ok || geometry.Track != track {
		s.transcriptScrollbar.pointer.SetGeometry(ScrollbarGeometry{}, false)
	}
	s.prepareTranscriptScrollbarMetrics(width)
	viewportRows = max(viewportRows, 1)
	state := &s.transcriptScrollbar
	contentLength := viewportRows
	if count := len(state.estimates); count > 0 {
		last := state.estimates[count-1]
		contentLength = max(last.start+last.rows, viewportRows)
	}
	if !state.pointer.IsDragging() {
		state.scroll = min(s.transcriptScrollbarOffset(top, anchor), contentLength-viewportRows)
	}
	geometry, ok := NewScrollbarGeometry(track, contentLength, state.scroll, viewportRows)
	if !ok {
		return ScrollbarGeometry{}, false
	}
	state.pointer.SetGeometry(geometry, true)
	state.marks = userMessageMarks(geometry, contentLength, state.userMessages)
	return geometry, true
}

func (s *ChatState) TranscriptSnapshot() *TranscriptSnapshot {
	return &TranscriptSnapshot{
		entries:           client.NewEntryList(s.entries.Range(0, s.entries.Len())),
		latestSeq:         s.latestSeq,
		lastCompactionSeq: s.lastCompactionSeq,
		renderCache:       defaultTranscriptRenderCache(),
	}
}

// entryIndex is the first entry that matches, or -1.
func (s *ChatState) entryIndex(matches func(*core.ChatEntry) bool) int {
	for index, entry := range s.entries.All() {
		if matches(&entry) {
			return index
		}
	}
	return -1
}

// invalidateRenderCache drops the cached rows and any selection over them,
// for a change to something other than the entries or the row settings.
func (s *ChatState) invalidateRenderCache() {
	s.renderCache.clear()
	s.renderCacheGeneration++
}

// restsOnOpeningReveal is whether the view still rests where the opening
// reveal put it, which the reader did not choose: no scroll has moved it
// since.
func (s *ChatState) restsOnOpeningReveal() bool {
	if s.revealedAnchor == nil {
		return false
	}
	row, ok := s.anchor.(TranscriptAnchorRow)
	if !ok || row.Row != 0 {
		return false
	}
	return row.Entry < s.entries.Len() && s.entries.At(row.Entry).StartSeq == s.revealedAnchor.replyStartSeq
}

func (s *ChatState) viewport(width int, height int) TranscriptViewport {
	s.resolveTranscriptPosition()
	if _, restoring := s.anchor.(TranscriptAnchorRestoring); restoring {
		return TranscriptViewport{
			rows:   []Line{emptyTranscriptRow(true)},
			anchor: s.anchor,
			top:    AnchorRow{},
		}
	}
	trailing := s.trailingEntries()
	s.prepareEntryRowsOn(currentRowSurface(width))
	top := AnchorRow{}
	if s.entries.Len() == 0 && len(trailing) == 0 {
		return TranscriptViewport{
			rows:   []Line{emptyTranscriptRow(s.transcriptLoading)},
			anchor: TranscriptAnchorBottom{},
			top:    top,
		}
	}
	// The opening reveal parks the view on the latest reply, but the reader
	// did not scroll there. Once something newer arrives, follow the tail
	// again. Explicit reader navigation clears this intent immediately, even
	// when it selects the same row.
	if s.revealedAnchor != nil {
		last := s.revealedAnchor.newestStartSeq
		if !s.restsOnOpeningReveal() {
			s.revealedAnchor = nil
		} else if s.entries.Len() == 0 || s.entries.At(s.entries.Len()-1).StartSeq != last {
			s.anchor = TranscriptAnchorBottom{}
			s.revealedAnchor = nil
		}
	}
	if s.revealLatestAgentOnDraw && anchorIsBottom(s.anchor) {
		s.revealLatestAgentOnDraw = false
		tail := s.tailViewport(height)
		latestAgent := -1
		for index := s.entries.Len() - 1; index >= 0; index = s.renderCache.step(s.entries, index, -1) {
			if entry := s.entries.At(index); entry.Role == core.ChatRoleAgent && strings.TrimSpace(entry.Text) != "" {
				latestAgent = index
				break
			}
		}
		agentIsAboveTail := latestAgent >= 0 &&
			(latestAgent < tail.top.entry || latestAgent == tail.top.entry && tail.top.row > 0)
		if !agentIsAboveTail {
			return tail
		}
		s.anchor = TranscriptAnchorRow{Entry: latestAgent, Row: 0}
		if s.entries.Len() > 0 {
			s.revealedAnchor = &revealedAnchor{
				replyStartSeq:  s.entries.At(latestAgent).StartSeq,
				newestStartSeq: s.entries.At(s.entries.Len() - 1).StartSeq,
			}
		}
	}
	if anchor, ok := s.anchor.(TranscriptAnchorRow); ok && anchor.Entry < s.entries.Len() {
		rows := make([]Line, 0, height)
		skip := anchor.Row
		for index := anchor.Entry; index < s.entries.Len(); index = s.renderCache.step(s.entries, index, 1) {
			lines := cachedEntryLines(s.entries, &s.renderCache, index)
			for _, line := range lines[min(skip, len(lines)):] {
				if len(rows) == height {
					break
				}
				rows = append(rows, line)
			}
			skip = 0
			if len(rows) == height {
				break
			}
		}
		for index := range trailing {
			for _, line := range s.renderTrailingEntry(&trailing[index], width) {
				if len(rows) == height {
					break
				}
				rows = append(rows, line)
			}
		}
		// Anchors inside the final screenful cannot fill the viewport; those
		// views already reach the newest row, so follow the tail instead of
		// painting a short page.
		if len(rows) == height {
			top := AnchorRow{entry: anchor.Entry, row: anchor.Row}
			return TranscriptViewport{
				rows:   rows,
				anchor: top.anchor(),
				top:    top,
			}
		}
	}
	return s.tailViewport(height)
}

// tailViewport is the last height rows, walking backwards from the newest
// entry. These rows always reach the newest row, so the anchor to store is
// Bottom.
func (s *ChatState) tailViewport(height int) TranscriptViewport {
	top := AnchorRow{}
	if height == 0 {
		return TranscriptViewport{
			rows:   []Line{},
			anchor: TranscriptAnchorBottom{},
			top:    top,
		}
	}
	// Input handlers reach this between frames, after an update may have
	// cleared the row cache; bring it in line before reading it. A cache
	// that is already current returns at once.
	s.prepareEntryRows()
	var trailing []Line
	trailingEntries := s.trailingEntries()
	for index := range trailingEntries {
		trailing = append(trailing, s.renderTrailingEntry(&trailingEntries[index], s.renderCache.width)...)
	}
	// reversed holds the rows newest first; it is reversed at the end, as
	// Rust pushes each row onto the front of a deque.
	reversed := make([]Line, 0, height)
	start := max(len(trailing)-height, 0)
	for index := len(trailing) - 1; index >= start; index-- {
		reversed = append(reversed, trailing[index])
	}
	for index := s.entries.Len() - 1; index >= 0; index = s.renderCache.step(s.entries, index, -1) {
		if len(reversed) >= height {
			break
		}
		lines := cachedEntryLines(s.entries, &s.renderCache, index)
		take := max(height-len(reversed), 0)
		start := max(len(lines)-take, 0)
		for row := len(lines) - 1; row >= start; row-- {
			reversed = append(reversed, lines[row])
		}
		top = AnchorRow{entry: index, row: start}
		if len(reversed) >= height {
			break
		}
	}
	if len(reversed) < height {
		// A short transcript starts at the origin even with omitted entries.
		top = AnchorRow{}
	}
	slices.Reverse(reversed)
	return TranscriptViewport{
		rows:   reversed,
		anchor: TranscriptAnchorBottom{},
		top:    top,
	}
}

func (s *ChatState) renderTrailingEntry(entry *core.ChatEntry, width int) []Line {
	rows := renderTranscriptEntry(entry, width, s.renderMode)
	if status, ok := s.submissionStatus(entry); ok {
		rows = append(rows, WrapStyledLine(
			Line{Spans: []Span{{Content: "  " + core.SanitizeTerminalLine(status), Style: Muted()}}},
			width,
			2,
		)...)
	}
	return rows
}

// trailingEntries: local activity, submissions, and unpublished notices
// survive rebuilds of the authoritative projection and yield when their
// durable rows arrive.
func (s *ChatState) trailingEntries() []core.ChatEntry {
	var rows []core.ChatEntry
	if fallback, ok := s.activeTerminalFallback(); ok {
		rows = append(rows, fallback)
	}
	rows = append(rows, s.submissionEntries()...)
	rows = append(rows, s.noticeEntries()...)
	return rows
}

// activeTerminalFallback is a live, non-durable tool card for ACP terminals
// whose agent omitted the matching tool-call update. It disappears on exit
// and yields immediately when a real transcript tool claims an active
// terminal.
func (s *ChatState) activeTerminalFallback() (core.ChatEntry, bool) {
	var unclaimed []*core.ActiveAgentTerminal
	for index := range s.activeAgentTerminals {
		terminal := &s.activeAgentTerminals[index]
		if _, claimed := s.claimedAgentTerminals[terminal.TerminalID]; !claimed {
			unclaimed = append(unclaimed, terminal)
		}
	}
	sort.SliceStable(unclaimed, func(i, j int) bool {
		return unclaimed[i].StartedAtMs < unclaimed[j].StartedAtMs
	})
	if len(unclaimed) == 0 {
		return core.ChatEntry{}, false
	}
	oldest := unclaimed[0]
	var startedAt *uint64
	if seconds := oldest.StartedAtMs / 1_000; seconds >= 0 {
		value := uint64(seconds)
		startedAt = &value
	}
	elapsed := client.FormatTurnClock(core.EpochSeconds(), startedAt)
	command := compactTerminalCommand(oldest.Command)
	var text string
	if len(unclaimed) == 1 {
		text = l10n.F("%s\nRunning · %s", command, elapsed)
	} else {
		text = l10n.F("%d shell commands active\nOldest: %s\nRunning · %s", len(unclaimed), command, elapsed)
	}
	return core.ChatEntryTool(s.latestSeq, text, nil, core.ToolStatusRunning), true
}

// prepareEntryRows brings the row cache in line with the current entries
// before a scroll traversal. A collapsed run can cross hundreds of entries,
// so doing the whole collapse pass again for every zero-row member would be
// quadratic.
func (s *ChatState) prepareEntryRows() {
	s.prepareEntryRowsOn(s.renderCache.transcriptRowSurface)
}

// transcriptDayChanged is whether the local day has moved on since the rows
// were drawn.
func (s *ChatState) transcriptDayChanged() bool {
	return s.renderCache.width != 0 && s.renderCache.localDay != chatLocalToday()
}

func (c *CachedEntry) toolRows(seq uint64) (toolRowRange, bool) {
	if c != nil {
		for _, item := range c.tools {
			if !item.toggle && item.startSeq == seq {
				return item, true
			}
		}
	}
	return toolRowRange{}, false
}

func (s *ChatState) prepareEntryRowsOn(surface transcriptRowSurface) {
	previous := s.renderCache.entries
	prevExpanded := s.renderCache.expandedToolCalls
	prevVersion := s.renderCache.rowsVersion
	prepareRenderCache(
		s.entries,
		&s.renderCache,
		surface,
		s.renderMode,
		s.toolDisplay,
		false,
		s.expandedToolCalls, s.expandedToolGroups,
		s.expandedDisclosures,
	)
	if s.renderCache.rowsVersion == prevVersion || s.renderCache.width == 0 {
		return
	}
	anchor, ok := s.anchor.(TranscriptAnchorRow)
	if !ok || anchor.Entry >= len(previous) || anchor.Entry >= s.entries.Len() {
		return
	}
	seq := s.entries.At(anchor.Entry).StartSeq
	old, ok := previous[anchor.Entry].toolRows(seq)
	if !ok || anchor.Row < old.start || anchor.Row >= old.end {
		return
	}
	lines := cachedEntryLines(s.entries, &s.renderCache, anchor.Entry)
	cached := s.renderCache.entries[anchor.Entry]
	current, ok := cached.toolRows(seq)
	if !ok {
		// Leaving grouped output removes the streak prefix.
		if old.start > 0 && len(lines) > 0 && len(cached.tools) == 0 {
			anchor.Row = min(anchor.Row-old.start, len(lines)-1)
			s.anchor = anchor
		}
		return
	}
	// Opening a summary changes its meaning from content to header. Only
	// follow the content offset when both renders show the same section.
	_, wasExpanded := prevExpanded[seq]
	_, nowExpanded := s.expandedToolCalls[seq]
	row := min(current.start+(anchor.Row-old.start), current.end-1)
	if wasExpanded == nowExpanded && old.contentStart < old.end && current.contentStart < current.end {
		if anchor.Row >= old.contentStart {
			row = min(current.contentStart+(anchor.Row-old.contentStart), current.end-1)
		} else {
			// A compact grouped call puts the status on its first summary row.
			row = min(current.start+(anchor.Row-old.start), max(current.contentStart-1, current.start))
		}
	}
	if row != anchor.Row {
		anchor.Row = row
		s.anchor = anchor
	}
}

// entryRows is the rendered row count for one entry after prepareEntryRows.
func (s *ChatState) entryRows(index int) int {
	return len(cachedEntryLines(s.entries, &s.renderCache, index))
}

// resolvedAnchor is the anchor the current view is showing, resolving Bottom
// into the concrete entry and row at the top of the viewport. Nil before the
// first draw, when no width is known to wrap against.
func (s *ChatState) resolvedAnchor() TranscriptAnchor {
	// An empty transcript has no rows to anchor to, and its render cache has
	// no entry to read.
	if s.renderCache.width == 0 || s.entries.Len() == 0 {
		return nil
	}
	switch s.anchor.(type) {
	case TranscriptAnchorRestoring:
		return nil
	case TranscriptAnchorRow:
		s.prepareEntryRows()
		if updated, ok := s.anchor.(TranscriptAnchorRow); ok && updated.Entry < s.entries.Len() {
			return updated
		}
	default:
	}
	return s.tailViewport(max(s.lastViewportHeight, 1)).top.anchor()
}

// jumpToUserMessage moves the view to the previous or next message the user
// wrote, so that message starts at the top. Prompts Hel generated and entries
// the Rich mode hides are skipped. Past the newest message the view follows
// the tail again; before the oldest it stays where it is.
func (s *ChatState) jumpToUserMessage(forward bool) bool {
	before := s.anchor
	current, ok := s.resolvedAnchor().(TranscriptAnchorRow)
	if !ok {
		return false
	}
	s.prepareEntryRows()
	direction, from := 1, current.Entry
	if !forward {
		direction = -1
		// A message scrolled partly off the top is the first stop back.
		if current.Row > 0 {
			from++
		}
	}
	anchor := before
	if forward {
		anchor = TranscriptAnchorBottom{}
	}
	for {
		from = s.renderCache.step(s.entries, from, direction)
		if from < 0 || from >= s.entries.Len() {
			break
		}
		if entry := s.entries.At(from); entry.IsUserAuthored() {
			anchor = TranscriptAnchorRow{Entry: from}
			break
		}
	}
	s.setAnchor(anchor)
	return s.anchor != before
}

func (s *ChatState) scrollHistoryUp(rows int) bool {
	current, ok := s.resolvedAnchor().(TranscriptAnchorRow)
	if !ok {
		// Either no draw has happened yet, or the transcript is shorter than
		// the viewport and has nothing above it.
		return false
	}
	before := s.anchor
	s.prepareEntryRows()
	entry, row := current.Entry, current.Row
	remaining := rows
	for remaining > 0 {
		if row > 0 {
			step := min(remaining, row)
			row -= step
			remaining -= step
		} else if entry > 0 {
			entry = max(s.renderCache.step(s.entries, entry, -1), 0)
			row = s.entryRows(entry)
		} else {
			break
		}
	}
	s.setAnchor(TranscriptAnchorRow{Entry: entry, Row: row})
	return s.anchor != before
}

func (s *ChatState) scrollHistoryDown(rows int) bool {
	current, ok := s.resolvedAnchor().(TranscriptAnchorRow)
	if !ok {
		return false
	}
	before := s.anchor
	s.prepareEntryRows()
	entry, row := current.Entry, current.Row
	remaining := rows
	for entry < s.entries.Len() {
		available := max(s.entryRows(entry)-row, 0)
		if remaining < available {
			row += remaining
			break
		}
		remaining -= available
		entry = s.renderCache.step(s.entries, entry, 1)
		row = 0
	}
	if entry >= s.entries.Len() {
		s.setAnchor(TranscriptAnchorBottom{})
		return s.anchor != before
	}
	position := AnchorRow{entry: entry, row: row}
	// A scroll step can land exactly on the first row of the final
	// screenful. That page fills the viewport, but it is still the live tail
	// and must resume following new output. Resolve this on input so ordinary
	// render frames do not have to scan the tail twice.
	var anchor TranscriptAnchor
	if s.tailViewport(max(s.lastViewportHeight, 1)).top == position {
		anchor = TranscriptAnchorBottom{}
	} else {
		anchor = position.anchor()
	}
	s.setAnchor(anchor)
	return s.anchor != before
}

// transcriptRowLayout is what the current rendered rows depend on wholesale.
func (s *ChatState) transcriptRowLayout() TranscriptRowLayout {
	return TranscriptRowLayout{
		inputs:     s.renderCache.transcriptRowInputs,
		generation: s.renderCacheGeneration,
	}
}

// registerTranscriptSurface registers the transcript's selectable surface
// for this frame.
//
// gestureActive says whether the engine still owns a transcript selection.
// While it does the base anchor stays frozen and this frame's top is reported
// as an offset walked from the previous frame's; when it does not, the base
// is re-pinned here so the next gesture starts from a space that matches the
// screen.
func (s *ChatState) registerTranscriptSurface(inner uv.Rectangle, top AnchorRow, visibleRows int, atTail bool, gestureActive bool) {
	layout := s.transcriptRowLayout()
	var frozen *TranscriptSelectionSpace
	if space := s.transcriptSelection; space != nil &&
		gestureActive && space.layout == layout && space.base.entry < s.entries.Len() {
		copied := *space
		frozen = &copied
	}
	if gestureActive && frozen == nil && s.transcriptSelection != nil {
		s.transcriptSelectionInvalid = true
	}
	var topRow int
	if frozen != nil {
		if delta, ok := s.rowsBetween(frozen.prevTop, top); ok {
			frozen.offsetRows = core.SaturatingAddInt64(frozen.offsetRows, delta)
			frozen.prevTop = top
			s.transcriptSelection = frozen
			topRow = selectionRow(frozen.offsetRows)
		} else {
			s.transcriptSelectionInvalid = true
			topRow = s.pinTranscriptSelection(top, layout)
		}
	} else {
		topRow = s.pinTranscriptSelection(top, layout)
	}
	// A viewport that reaches the newest row reports its exact end, so a drag
	// held below it stops extending; anything above the tail claims room
	// beyond the screen, which is what keeps auto-scroll armed.
	totalRows := transcriptSaturatingAdd(topRow, visibleRows)
	if !atTail {
		totalRows = transcriptSaturatingAdd(totalRows, selectionScrollMarginRows)
	}
	s.frameSurfaces.Push(SurfaceFrameScrollable(
		SurfaceIdTranscript{},
		inner,
		topRow,
		totalRows,
	))
}

// rebuildTranscriptClickTargets rebuilds frame-local expansion targets from
// the same cached rows that were just painted. Keeping these targets
// transient avoids stale coordinates after wrapping, scrolling, or a collapse
// change.
func (s *ChatState) rebuildTranscriptClickTargets(inner uv.Rectangle, top AnchorRow, visibleRows int) {
	s.transcriptClickTargets = s.transcriptClickTargets[:0]
	if visibleRows == 0 || inner.Dx() == 0 || top.entry >= s.entries.Len() {
		return
	}
	if s.renderMode == client.TranscriptRenderModeRaw {
		return
	}

	screenOffset := 0
	skip := top.row
	entries := s.entries
	cache := &s.renderCache
	targets := &s.transcriptClickTargets
	for index := top.entry; index < entries.Len(); index = cache.step(entries, index, 1) {
		if screenOffset >= visibleRows {
			break
		}
		collapse := cache.collapse[index]
		cachedEntryLines(entries, cache, index)
		cached := cache.entries[index]
		lines := cached.lines
		entryStart := screenOffset
		visibleLineCount := min(max(len(lines)-skip, 0), max(visibleRows-screenOffset, 0))
		if visibleLineCount == 0 {
			skip = 0
			continue
		}
		entry := entries.At(index)
		if cached.disclosure != nil {
			for _, event := range cached.disclosure.Disclosures {
				start := max(event.Start, skip)
				end := min(event.End, skip+visibleLineCount)
				if start >= end {
					continue
				}
				*targets = append(*targets, TranscriptClickTarget{
					Rect: uv.Rect(
						inner.Min.X,
						inner.Min.Y+entryStart+start-skip,
						inner.Dx(),
						end-start,
					),
					StartSeq:   entry.StartSeq,
					Disclosure: event.ID,
				})
			}
		} else {
			switch {
			case collapse.Kind == client.EntryCollapseExpanded:
				addWholeToolRows(targets, inner, entryStart, skip, lines, entry.StartSeq)
			case collapse.Kind == client.EntryCollapseNone &&
				(entry.Role == core.ChatRoleTool || entry.ToolDetailTrimmed):
				addWholeToolRows(targets, inner, entryStart, skip, lines, entry.StartSeq)
			case collapse.Kind == client.EntryCollapseSummary || collapse.Kind == client.EntryCollapseGroupMember:
				for _, tool := range cached.tools {
					start, end := max(skip, tool.start), min(skip+visibleLineCount, tool.end)
					if end > start {
						*targets = append(*targets, TranscriptClickTarget{Rect: uv.Rect(inner.Min.X, inner.Min.Y+entryStart+start-skip, inner.Dx(), end-start), StartSeq: tool.startSeq, GroupToggle: tool.toggle})
					}
				}
			}
		}
		screenOffset = transcriptSaturatingAdd(screenOffset, visibleLineCount)
		skip = 0
	}
}

// recordTranscriptLinkFrame remembers where this frame drew the transcript,
// for transcriptLinkAt.
func (s *ChatState) recordTranscriptLinkFrame(inner uv.Rectangle, top AnchorRow, visibleRows int) {
	s.transcriptLinkFrame = &TranscriptLinkFrame{inner: inner, top: top, visibleRows: visibleRows}
}

// findRowLink is the destination of the link drawn at column of row, if any.
func findRowLink(links []RowLink, row int, column int) (string, bool) {
	for _, link := range links {
		if link.Row == row && column >= link.Start && column < link.End {
			return link.URL, true
		}
	}
	return "", false
}

// transcriptLinkAt is the destination of the link drawn at a screen cell of
// the last transcript frame. Only the clicked entry is rendered again, with
// link tracking, so ordinary frames pay nothing for links.
func (s *ChatState) transcriptLinkAt(column int, row int) (string, bool) {
	frame := s.transcriptLinkFrame
	if frame == nil || s.renderCache.revision != s.entries.Revision() || len(s.renderCache.entries) != s.entries.Len() {
		return "", false
	}
	if !uv.Pos(column, row).In(frame.inner) {
		return "", false
	}
	target := row - frame.inner.Min.Y
	if target >= frame.visibleRows {
		return "", false
	}
	column -= frame.inner.Min.X
	screenOffset := 0
	skip := frame.top.row
	for index := frame.top.entry; index < s.entries.Len(); index = s.renderCache.step(s.entries, index, 1) {
		collapse := s.renderCache.collapse[index]
		rows := len(cachedEntryLines(s.entries, &s.renderCache, index))
		visible := max(rows-skip, 0)
		if target < screenOffset+visible {
			entryRow := skip + (target - screenOffset)
			if cached := s.renderCache.entries[index]; cached != nil && cached.disclosure != nil {
				return findRowLink(cached.disclosure.Links, entryRow, column)
			}
			// The view cachedEntryLines drew the entry with.
			var mode client.TranscriptRenderMode
			var tool ToolView
			switch collapse.Kind {
			case client.EntryCollapseSummary, client.EntryCollapseGroupMember:
				return findRowLink(s.renderCache.entries[index].groupTrack.Links, entryRow, column)
			case client.EntryCollapseNone:
				mode, tool = s.renderCache.mode, s.renderCache.tools.view()
			case client.EntryCollapseExpanded:
				mode, tool = client.TranscriptRenderModeRich, ToolViewExpanded{}
			default:
				return "", false
			}
			entry := s.entries.At(index)
			track := trackTranscriptEntry(
				s.renderCache.detailEntry(&entry, collapse),
				s.renderCache.width,
				mode,
				tool,
			)
			return findRowLink(track.Links, entryRow, column)
		}
		screenOffset += visible
		skip = 0
	}
	return "", false
}

// toggleTranscriptAt toggles a tool or transcript disclosure at a frame-local screen
// coordinate. The selection router calls this only for a synthetic click, so
// ordinary mouse-down events remain owned by drag selection.
func (s *ChatState) toggleTranscriptAt(column int, row int) bool {
	position := uv.Pos(column, row)
	index := slices.IndexFunc(s.transcriptClickTargets, func(target TranscriptClickTarget) bool {
		return position.In(target.Rect)
	})
	if index < 0 {
		return false
	}
	target := s.transcriptClickTargets[index]
	anchor, hasRowAnchor := s.anchor.(TranscriptAnchorRow)
	anchorInClickedTool := false
	if hasRowAnchor && target.Disclosure == nil && !target.GroupToggle && anchor.Entry < s.entries.Len() && s.entries.At(anchor.Entry).StartSeq == target.StartSeq {
		if anchor.Entry < len(s.renderCache.entries) {
			if cached := s.renderCache.entries[anchor.Entry]; cached != nil && len(cached.tools) > 0 {
				for _, item := range cached.tools {
					if !item.toggle && item.startSeq == target.StartSeq && anchor.Row >= item.start && anchor.Row < item.end {
						anchorInClickedTool = true
						break
					}
				}
			} else {
				anchorInClickedTool = true
			}
		} else {
			anchorInClickedTool = true
		}
	}
	closedTool := false
	if key := target.Disclosure; key != nil {
		if s.expandedDisclosures == nil {
			s.expandedDisclosures = map[TranscriptDisclosureId]struct{}{}
		}
		if _, open := s.expandedDisclosures[key]; !open {
			s.expandedDisclosures[key] = struct{}{}
		} else {
			delete(s.expandedDisclosures, key)
			// A body click can collapse the event containing the viewport
			// top. Keep its header visible instead of skipping later text.
			if anchor, ok := s.anchor.(TranscriptAnchorRow); ok &&
				anchor.Entry < len(s.renderCache.entries) &&
				s.renderCache.entries[anchor.Entry] != nil &&
				s.renderCache.entries[anchor.Entry].disclosure != nil {
				for _, event := range s.renderCache.entries[anchor.Entry].disclosure.Disclosures {
					if event.ID != key {
						continue
					}
					if anchor.Row >= event.Start && anchor.Row < event.End {
						s.anchor = TranscriptAnchorRow{Entry: anchor.Entry, Row: event.Start}
					}
					break
				}
			}
		}
	} else if target.GroupToggle {
		if _, open := s.expandedToolGroups[target.StartSeq]; open {
			delete(s.expandedToolGroups, target.StartSeq)
			for i, state := range s.renderCache.collapse {
				if state.Kind != client.EntryCollapseSummary {
					continue
				}
				group := s.entries.CollapsedStreak(i, state.End)
				if group.Key == target.StartSeq {
					cutoff := len(group.Tools) - client.DefaultVisibleToolGroupSize
					for j := 0; j < cutoff; j++ {
						delete(s.expandedToolCalls, s.entries.At(group.Tools[j]).StartSeq)
					}
					break
				}
			}
		} else {
			if s.expandedToolGroups == nil {
				s.expandedToolGroups = map[uint64]struct{}{}
			}
			s.expandedToolGroups[target.StartSeq] = struct{}{}
		}
	} else if _, open := s.expandedToolCalls[target.StartSeq]; open {
		delete(s.expandedToolCalls, target.StartSeq)
		closedTool = true
	} else {
		if s.expandedToolCalls == nil {
			s.expandedToolCalls = map[uint64]struct{}{}
		}
		s.expandedToolCalls[target.StartSeq] = struct{}{}
		if index := s.entryIndex(func(entry *core.ChatEntry) bool {
			return entry.StartSeq == target.StartSeq &&
				(entry.Role == core.ChatRoleTool || entry.ToolDetailTrimmed)
		}); index >= 0 {
			s.queueToolDetail(index, true)
		}
	}

	// Keep a scrolled tool body anchored to its header when it closes, or to
	// its group's fold toggle if closing folded the call away.
	if hasRowAnchor && target.Disclosure == nil && anchor.Entry < s.entries.Len() {
		if closedTool && anchorInClickedTool {
			if s.renderCache.width == 0 {
				s.anchor = TranscriptAnchorRow{Entry: anchor.Entry, Row: 0}
			} else {
				s.prepareEntryRows()
				if s.entryRows(anchor.Entry) == 0 {
					head := anchor.Entry
					if collapse := s.renderCache.collapse[anchor.Entry]; collapse.Kind == client.EntryCollapseGroupMember {
						head = collapse.Head
					}
					cachedEntryLines(s.entries, &s.renderCache, head)
					s.anchor = TranscriptAnchorRow{Entry: head, Row: toolToggleRow(s.renderCache.entries[head])}
				} else {
					row := 0
					if cached := s.renderCache.entries[anchor.Entry]; cached != nil && len(cached.tools) > 0 {
						found := false
						for _, item := range cached.tools {
							if !item.toggle && item.startSeq == target.StartSeq {
								row = item.start
								found = true
								break
							}
						}
						if !found {
							row = toolToggleRow(cached)
						}
					}
					s.anchor = TranscriptAnchorRow{Entry: anchor.Entry, Row: row}
				}
			}
		} else if target.GroupToggle && s.renderCache.width > 0 {
			s.prepareEntryRows()
			collapse := s.renderCache.collapse[anchor.Entry]
			head := anchor.Entry
			if collapse.Kind == client.EntryCollapseGroupMember {
				head = collapse.Head
			}
			if collapse.Kind == client.EntryCollapseSummary || collapse.Kind == client.EntryCollapseGroupMember {
				if s.entryRows(anchor.Entry) == 0 || (anchor.Entry == head && anchor.Row >= s.entryRows(head)) {
					cachedEntryLines(s.entries, &s.renderCache, head)
					s.anchor = TranscriptAnchorRow{Entry: head, Row: toolToggleRow(s.renderCache.entries[head])}
				}
			}
		}
	}
	s.transcriptSelection = nil
	s.transcriptSelectionInvalid = true
	s.transcriptClickTargets = s.transcriptClickTargets[:0]
	return true
}

func toolToggleRow(cached *CachedEntry) int {
	if cached == nil {
		return 0
	}
	for _, item := range cached.tools {
		if item.toggle {
			return item.start
		}
	}
	if len(cached.tools) > 0 {
		return cached.tools[0].start
	}
	return 0
}

// pinTranscriptSelection restarts the row space at the viewport top, and
// reports the content row that top now sits at.
func (s *ChatState) pinTranscriptSelection(top AnchorRow, layout TranscriptRowLayout) int {
	s.transcriptSelection = &TranscriptSelectionSpace{
		base:    top,
		prevTop: top,
		layout:  layout,
	}
	return selectionRow(0)
}

// TranscriptSelectionInvalidated is whether the transcript's selection row
// space stopped describing the rows on screen since the last call, so the
// caller drops the selection.
func (s *ChatState) TranscriptSelectionInvalidated() bool {
	invalid := s.transcriptSelectionInvalid
	s.transcriptSelectionInvalid = false
	return invalid
}

// rowsBetween is the rendered rows from from to to, negative when to sits
// above it.
//
// False when the walk would cross more rows or entries than
// selectionWalkBudget allows: only a drag's own movement belongs in this row
// space, and a jump across the deep past is not worth rendering every entry
// in between to measure.
func (s *ChatState) rowsBetween(from AnchorRow, to AnchorRow) (int64, bool) {
	if from == to {
		return 0, true
	}
	start, end, sign := from, to, int64(1)
	if !from.less(to) {
		start, end, sign = to, from, -1
	}
	if end.entry >= s.entries.Len() {
		return 0, false
	}
	s.prepareEntryRows()
	var rows int
	if start.entry == end.entry {
		rows = max(end.row-start.row, 0)
	} else {
		rows = max(s.entryRows(start.entry)-start.row, 0)
		visited := 0
		for index := s.renderCache.step(s.entries, start.entry, 1); index < end.entry; index = s.renderCache.step(s.entries, index, 1) {
			visited++
			rows = transcriptSaturatingAdd(rows, s.entryRows(index))
			if visited > selectionWalkBudget || rows > selectionWalkBudget {
				return 0, false
			}
		}
		rows = transcriptSaturatingAdd(rows, end.row)
	}
	if rows > selectionWalkBudget {
		return 0, false
	}
	return sign * int64(rows), true
}

// anchorOffsetBy is the position offset rendered rows from from, clamped to
// the ends of the transcript. False when the walk exceeds the budget.
func (s *ChatState) anchorOffsetBy(from AnchorRow, offset int64) (AnchorRow, bool) {
	if from.entry >= s.entries.Len() {
		return AnchorRow{}, false
	}
	if offset > selectionWalkBudget || offset < -selectionWalkBudget {
		return AnchorRow{}, false
	}
	remaining := int(offset)
	if remaining < 0 {
		remaining = -remaining
	}
	s.prepareEntryRows()
	entry, row := from.entry, from.row
	steps := 0
	for remaining > 0 {
		steps++
		if steps > selectionWalkBudget {
			return AnchorRow{}, false
		}
		if offset > 0 {
			rows := s.entryRows(entry)
			available := max(rows-row, 0)
			if available > remaining {
				row += remaining
				remaining = 0
			} else {
				remaining -= available
				next := s.renderCache.step(s.entries, entry, 1)
				if next >= s.entries.Len() {
					row = rows
					break
				}
				entry = next
				row = 0
			}
		} else if row > 0 {
			step := min(remaining, row)
			row -= step
			remaining -= step
		} else if entry > 0 {
			entry = max(s.renderCache.step(s.entries, entry, -1), 0)
			row = s.entryRows(entry)
		} else {
			break
		}
	}
	return AnchorRow{entry: entry, row: row}, true
}

// transcriptRowsFrom is count rendered rows starting at start, from the
// render cache, with how copying each gives back its text (Rust's
// Vec<(Line, RowCopy)>; the rows carry no selected columns).
//
// Copies come from rendering each entry again with tracking, as
// transcriptLinkAt does.
func (s *ChatState) transcriptRowsFrom(start AnchorRow, count int) ([]CopiedRow, bool) {
	if start.entry >= s.entries.Len() || count > selectionWalkBudget {
		return nil, false
	}
	s.prepareEntryRows()
	width := s.renderCache.width
	rows := make([]CopiedRow, 0, count)
	skip := start.row
	visited := 0
	for index := start.entry; index < s.entries.Len(); index = s.renderCache.step(s.entries, index, 1) {
		visited++
		if visited > selectionWalkBudget {
			return nil, false
		}
		lines := cachedEntryLines(s.entries, &s.renderCache, index)
		wanted := min(max(len(lines)-skip, 0), count-len(rows))
		if wanted == 0 {
			skip = 0
			continue
		}
		picked := slices.Clone(lines[skip : skip+wanted])
		collapse := s.renderCache.collapse[index]
		var copies []rowCopy
		if cached := s.renderCache.entries[index]; cached != nil && cached.disclosure != nil {
			copies = slices.Clone(cached.disclosure.Copies)
		} else {
			// Grouped rows already have their copy offsets in groupTrack.
			stored := s.entries.At(index)
			entry := s.renderCache.detailEntry(&stored, collapse)
			switch collapse.Kind {
			case client.EntryCollapseSummary, client.EntryCollapseGroupMember:
				copies = s.renderCache.entries[index].groupTrack.Copies
			case client.EntryCollapseNone:
				copies = trackTranscriptEntry(entry, width, s.renderCache.mode, s.renderCache.tools.view()).Copies
			case client.EntryCollapseExpanded:
				copies = trackTranscriptEntry(entry, width, client.TranscriptRenderModeRich, ToolViewExpanded{}).Copies
			default:
			}
		}
		for offset, line := range picked {
			var copy rowCopy
			if skip+offset < len(copies) {
				copy = copies[skip+offset]
			}
			rows = append(rows, CopiedRow{Line: line, Copy: copy})
		}
		skip = 0
		if len(rows) == count {
			break
		}
	}
	return rows, true
}

// TranscriptSelectionText is the transcript text a finished selection
// covers.
//
// Rows come from the render cache, so rows scrolled out of the viewport are
// copied without the frame buffer holding them. Only endpoints that cut a row
// mid-column go back through a one-row render, which is what gives the
// engine the cells it needs to slice wide characters.
func (s *ChatState) TranscriptSelectionText(selection *SelectionRange) (string, bool) {
	if s.transcriptSelection == nil {
		return "", false
	}
	space := *s.transcriptSelection
	width := s.renderCache.width
	if width == 0 {
		return "", false
	}
	offset := int64(selection.Start.Row) - selectionBaseRow
	start, ok := s.anchorOffsetBy(space.base, offset)
	if !ok {
		return "", false
	}
	if selection.End.Row < selection.Start.Row {
		return "", false
	}
	count := selection.End.Row - selection.Start.Row + 1
	rows, ok := s.transcriptRowsFrom(start, count)
	if !ok {
		return "", false
	}
	for index := range rows {
		row := transcriptSaturatingAdd(selection.Start.Row, index)
		rows[index].First, rows[index].Last, rows[index].Selected = selection.ColumnsOn(row, width)
	}
	return copiedRowsText(rows, width), true
}

// CopiedRow is one row handed to copiedRowsText: Rust's
// (&Line, RowCopy, Option<(u16, u16)>). Selected says whether First..=Last
// limits the copied cells; false copies the whole row (Rust's None).
type CopiedRow struct {
	Line     Line
	Copy     rowCopy
	Selected bool
	First    int
	Last     int
}

// copiedRowsText is the text of selected rows: each row without its
// decoration cells, and a row that wrapping split from the one above joined
// back onto it rather than starting a new line.
func copiedRowsText(rows []CopiedRow, width int) string {
	var text strings.Builder
	for index, row := range rows {
		if index > 0 {
			if row.Copy.joins != nil {
				text.WriteString(*row.Copy.joins)
			} else {
				text.WriteString("\n")
			}
		}
		first, last := 0, max(width-1, 0)
		if row.Selected {
			first, last = row.First, row.Last
		}
		first = max(first, min(row.Copy.lead, math.MaxUint16))
		if first > last {
			continue
		}
		if first > 0 || last+1 < width {
			text.WriteString(slicedRowText(row.Line, width, first, last))
		} else {
			text.WriteString(rowText(row.Line))
		}
	}
	return text.String()
}

// rowText is one cached transcript row as plain text.
func rowText(line Line) string {
	var text strings.Builder
	for _, span := range line.Spans {
		text.WriteString(span.Content)
	}
	return strings.TrimRightFunc(text.String(), unicode.IsSpace)
}

// targetRow is inner.y.saturating_add(u16::try_from(offset).unwrap_or(u16::MAX)).
func targetRow(inner uv.Rectangle, offset int) int {
	return inner.Min.Y + min(offset, math.MaxUint16)
}

func addWholeToolRows(targets *[]TranscriptClickTarget, inner uv.Rectangle, screenStart int, skip int, lines []Line, startSeq uint64) {
	for lineIndex := skip; lineIndex < len(lines); lineIndex++ {
		row := targetRow(inner, screenStart+lineIndex-skip)
		if row >= inner.Max.Y {
			break
		}
		*targets = append(*targets, TranscriptClickTarget{
			Rect:     uv.Rect(inner.Min.X, row, inner.Dx(), 1),
			StartSeq: startSeq,
		})
	}
}

// slicedRowText is one cached transcript row cut to first..=last.
//
// The row is drawn the way the transcript draws it, so the engine slices the
// same cells that are on screen rather than a second column model.
func slicedRowText(line Line, width int, first int, last int) string {
	area := uv.Rect(0, 0, width, 1)
	buffer := uv.NewBuffer(width, 1)
	NewParagraph(TextFrom(line)).Render(area, buffer)
	frame := SurfaceFrameFixed(SurfaceIdTranscript{}, area)
	return ExtractRows(buffer, &frame, &SelectionRange{
		Start: NewContentPos(0, first),
		End:   NewContentPos(0, last),
	})
}

const terminalCommandPreviewCharacters = 160

func compactTerminalCommand(command string) string {
	command = strings.Join(strings.Fields(core.SanitizeTerminalText(command)), " ")
	if utf8.RuneCountInString(command) <= terminalCommandPreviewCharacters {
		return command
	}
	var preview strings.Builder
	for index, character := range []rune(command) {
		if index == terminalCommandPreviewCharacters-1 {
			break
		}
		preview.WriteRune(character)
	}
	preview.WriteString("…")
	return preview.String()
}

// queueToolDiffstats asks for the summary of every finished tool call among
// the entries that changed a file.
func (s *ChatState) queueToolDiffstats() {
	scheduled := make(map[*core.TranscriptItem]struct{}, len(s.scheduledDiffstats))
	for _, entry := range s.entries.All() {
		item := entry.Source.Item
		if item == nil || len(entry.ToolDiffstats) == 0 || entry.ToolStatus == nil ||
			(*entry.ToolStatus != core.ToolStatusCompleted && *entry.ToolStatus != core.ToolStatusFailed) {
			continue
		}
		if _, asked := s.scheduledDiffstats[item]; !asked {
			s.pendingDiffstats = append(s.pendingDiffstats, item)
		}
		scheduled[item] = struct{}{}
	}
	s.scheduledDiffstats = scheduled
}
