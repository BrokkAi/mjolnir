// Port of mj-tui/src/session_usage_report.rs.

// Profiles' cancellable, read-only API cost comparison.

package tui

import (
	"cmp"
	"fmt"
	"maps"
	"math"
	"math/big"
	"slices"
	"strconv"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"
	uv "github.com/charmbracelet/ultraviolet"

	"github.com/BrokkAi/mjolnir/go/internal/chat"
	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
)

// UsageControl is a control of the usage dialog.
type UsageControl int

const (
	UsageControlProvider UsageControl = iota
	UsageControlProfile
	UsageControlSuspended
	// UsageControlHours is the hourly bar graph; its columns are the
	// selectable hours.
	UsageControlHours
	UsageControlChanges
	UsageControlProviders
	UsageControlRows
	UsageControlRefresh
	UsageControlClose
)

// usageRowKind identifies a selectable session or role row.
type usageRowKind int

const (
	usageRowSession usageRowKind = iota
	usageRowModel
	usageRowRole
	usageRowRoleModel
)

// UsageRow identifies one selectable row of the report, so the selection
// survives a reload. It is comparable with ==; an absent model has hasModel false.
type UsageRow struct {
	kind      usageRowKind
	sessionID string
	model     string
	hasModel  bool
	role      core.UsageAgentRole
}

// SessionUsageResult is the dialog's `Result<SessionUsageReport, String>`:
// Error is set for Err.
type SessionUsageResult struct {
	Report core.SessionUsageReport
	Error  *string
}

// usageHourPress is a left press on the hour graph: the bar it went down
// on, the modifiers held then, and whether a drag has left that bar.
type usageHourPress struct {
	index     int
	modifiers tea.KeyMod
	moved     bool
}

// SessionUsageDialog is the Usage Dashboard dialog.
type SessionUsageDialog struct {
	generation uint64
	query      core.SessionUsageQuery
	// report is nil while a read is in flight.
	report           *SessionUsageResult
	profiles         []string
	profileProviders map[string]string
	// hours are the latest bars, kept while a new read is in flight so the
	// graph the user clicked stays on screen.
	hours []core.HourlyUsage
	// hiddenHours is how many of the oldest hours the last frame had no room
	// to draw.
	hiddenHours int
	// hourAnchor is where a Shift range starts; hourCursor is the bar the
	// last hour selection went to.
	hourAnchor *int64
	hourCursor *int64
	// hourDragPreview is the range a left-button drag covers right now,
	// drawn but never queried until the button release commits it.
	hourDragPreview *core.UsageHours
	// hourGeometry and hourPitch are the bars' area and column pitch in the
	// last frame.
	hourGeometry uv.Rectangle
	hourPitch    int
	hourPress    *usageHourPress
	// expandedProviders are the provider rows showing their roles.
	expandedProviders map[string]struct{}
	// providerKeys is each Weekly Pace row's provider; nil for the
	// section heading.
	providerKeys []*string
	// paceExpanded shows every provider row; collapsed, the section is one
	// line naming the providers over pace.
	paceExpanded bool
	// expandedSessions are the session rows showing their models.
	expandedSessions map[string]struct{}
	selectedKey      *UsageRow
	rowKeys          []UsageRow
	selectedRow      int
	combo            chat.ComboBoxState[UsageControl]
	// popupOptions are the choices the open dropdown was opened with, so a
	// refreshed report cannot reinterpret its cursor.
	popupOptions []string
	form         chat.Dialog[UsageControl]
}

// filterOptions is the choices of a usage filter's dropdown, "All" first.
func (d *SessionUsageDialog) filterOptions(control UsageControl) []string {
	var choices []string
	switch control {
	case UsageControlProvider:
		names := map[string]struct{}{}
		for _, name := range d.profileProviders {
			names[name] = struct{}{}
		}
		choices = slices.Sorted(maps.Keys(names))
	case UsageControlProfile:
		for _, id := range d.profiles {
			if d.query.Provider != nil {
				if name, ok := d.profileProviders[id]; !ok || name != *d.query.Provider {
					continue
				}
			}
			choices = append(choices, id)
		}
	default:
		panic("usage filter control")
	}
	return append([]string{l10n.Tc("usage filter", "All")}, choices...)
}

// filterValue is the committed choice of a usage filter; nil for All.
func (d *SessionUsageDialog) filterValue(control UsageControl) *string {
	switch control {
	case UsageControlProvider:
		return d.query.Provider
	case UsageControlProfile:
		return d.query.Profile
	case UsageControlSuspended, UsageControlHours, UsageControlChanges, UsageControlProviders,
		UsageControlRows, UsageControlRefresh, UsageControlClose:
		panic("usage filter control")
	}
	panic("usage filter control")
}

// usageFilterIndex is the index in options of value, 0 (All) when it is
// absent.
func usageFilterIndex(options []string, value *string) int {
	if value == nil {
		return 0
	}
	for index := 1; index < len(options); index++ {
		if options[index] == *value {
			return index
		}
	}
	return 0
}

func (d *DashboardState) beginSessionUsageReport(profile *string) {
	d.usageRequestGeneration++
	form := chat.NewDialog[UsageControl]()
	form.Focus(UsageControlProvider)
	d.mode = ModeSessionUsageReport{&SessionUsageDialog{
		generation:        d.usageRequestGeneration,
		query:             core.SessionUsageQuery{Profile: profile},
		profiles:          slices.Sorted(maps.Keys(d.config.Get().Profiles)),
		profileProviders:  map[string]string{},
		hourPitch:         1,
		expandedProviders: map[string]struct{}{},
		paceExpanded:      true,
		expandedSessions:  map[string]struct{}{},
		form:              form,
	}}
}

// SessionUsageRequest is the identity the terminal task owner uses to cancel
// obsolete reads, while the dialog is open.
func (d *DashboardState) SessionUsageRequest() (uint64, core.SessionUsageQuery, bool) {
	dialog, ok := openMode[ModeSessionUsageReport](d.mode)
	if !ok {
		return 0, core.SessionUsageQuery{}, false
	}
	return dialog.generation, usageCloneQuery(dialog.query), true
}

// usageCloneQuery is SessionUsageQuery's Clone: the copy shares no pointer
// with the dialog's query.
func usageCloneQuery(query core.SessionUsageQuery) core.SessionUsageQuery {
	if query.Provider != nil {
		provider := *query.Provider
		query.Provider = &provider
	}
	if query.Profile != nil {
		profile := *query.Profile
		query.Profile = &profile
	}
	if query.HourStartMs != nil {
		hour := *query.HourStartMs
		query.HourStartMs = &hour
	}
	if query.HourStartsMs != nil {
		hours := slices.Clone(*query.HourStartsMs)
		query.HourStartsMs = &hours
	}
	return query
}

// ApplySessionUsageResult applies a finished read (err set for Rust's Err)
// when it still belongs to the open dialog.
func (d *DashboardState) ApplySessionUsageResult(generation uint64, report core.SessionUsageReport, err error) {
	if current, _, ok := d.SessionUsageRequest(); !ok || current != generation {
		return
	}
	if err != nil {
		d.SetFailureNotice(l10n.F("Usage Dashboard: %s", client.FailureText(err)))
	}
	dialog, ok := openMode[ModeSessionUsageReport](d.mode)
	if !ok {
		return
	}
	result := &SessionUsageResult{Report: report}
	if err != nil {
		text := client.FailureText(err)
		result = &SessionUsageResult{Error: &text}
	} else {
		if usageHourIdentity(dialog.hours) != usageHourIdentity(report.Hours) {
			dialog.hourGeometry = uv.Rectangle{}
			dialog.hourPress = nil
			dialog.hourDragPreview = nil
		}
		dialog.hours = slices.Clone(report.Hours)
		graphHours := map[int64]struct{}{}
		for _, hour := range report.Hours {
			graphHours[hour.StartMs] = struct{}{}
		}
		inGraph := func(hour int64) bool {
			_, ok := graphHours[hour]
			return ok
		}
		if dialog.hourAnchor != nil && !inGraph(*dialog.hourAnchor) {
			dialog.hourAnchor = nil
		}
		if dialog.hourCursor != nil && !inGraph(*dialog.hourCursor) {
			dialog.hourCursor = nil
		}
		visibleHours := dialog.hours[min(dialog.hiddenHours, len(dialog.hours)):]
		cursor := -1
		if dialog.hourCursor != nil {
			cursor = slices.IndexFunc(visibleHours, func(hour core.HourlyUsage) bool { return hour.StartMs == *dialog.hourCursor })
		}
		if cursor < 0 {
			cursor = max(len(visibleHours)-1, 0)
		}
		// Declare the chart only while the last frame drew it, so a refresh
		// never brings back a chart the compact layout leaves out.
		if dialog.form.IsEnabled(UsageControlHours) {
			kind := chat.ControlKindTabs{Len: len(visibleHours), Selected: cursor, Identity: usageHourIdentity(visibleHours)}
			dialog.form.DeclareWithEnabled(UsageControlHours, kind, len(visibleHours) > 0)
		} else {
			dialog.form.SetSelected(UsageControlHours, cursor)
		}
		profiles := map[string]struct{}{}
		for _, profile := range report.Profiles {
			profiles[profile] = struct{}{}
		}
		for profile := range report.ProfileProviders {
			profiles[profile] = struct{}{}
		}
		dialog.profiles = slices.Sorted(maps.Keys(profiles))
		dialog.profileProviders = maps.Clone(report.ProfileProviders)
		providerRemoved := false
		if selected := dialog.query.Provider; selected != nil {
			providerRemoved = !slices.Contains(slices.Collect(maps.Values(dialog.profileProviders)), *selected)
		}
		if providerRemoved {
			dialog.query.Provider = nil
		}
		profileMoved := dialog.query.Profile != nil &&
			(!slices.Contains(dialog.profiles, *dialog.query.Profile) || !dialog.query.IncludesProfile(dialog.query.Profile, dialog.profileProviders))
		if profileMoved {
			dialog.query.Profile = nil
		}
		reload := providerRemoved || profileMoved
		if selected := dialog.query.HourStartsMs; selected != nil {
			before := len(*selected)
			*selected = slices.DeleteFunc(*selected, func(hour int64) bool { return !inGraph(hour) })
			if len(*selected) == 0 {
				dialog.query.HourStartsMs = nil
				dialog.hourAnchor = nil
				dialog.hourCursor = nil
			}
			remaining := 0
			if dialog.query.HourStartsMs != nil {
				remaining = len(*dialog.query.HourStartsMs)
			}
			reload = reload || remaining != before || dialog.query.HourStartsMs == nil
		}
		if reload {
			d.usageRequestGeneration++
			dialog.generation = d.usageRequestGeneration
			dialog.report = nil
			return
		}
	}
	dialog.report = result
}

// usageKeyModifiers is a key or mouse event's modifiers as crossterm's
// KeyModifiers carries them: without the lock states.
func usageKeyModifiers(mod tea.KeyMod) tea.KeyMod {
	return mod &^ (tea.ModCapsLock | tea.ModNumLock | tea.ModScrollLock)
}

// usageHoursBetween is the start of every hour whose index lies between a
// and b, both included.
func usageHoursBetween(hours []core.HourlyUsage, a, b int) core.UsageHours {
	var starts []int64
	for index, hour := range hours {
		if min(a, b) <= index && index <= max(a, b) {
			starts = append(starts, hour.StartMs)
		}
	}
	return core.NewUsageHours(starts...)
}

func (d *DashboardState) handleSessionUsageReportEvent(event tea.Msg, dialog SessionUsageDialog) DashboardAction {
	var modifiers *tea.KeyMod
	switch msg := event.(type) {
	case tea.MouseMsg:
		mod := usageKeyModifiers(msg.Mouse().Mod)
		modifiers = &mod
	case tea.KeyMsg:
		mod := usageKeyModifiers(msg.Key().Mod)
		modifiers = &mod
	}
	dragged := false
	if mouse, ok := event.(tea.MouseMsg); ok {
		pointer := mouse.Mouse()
		mod := usageKeyModifiers(pointer.Mod)
		index := -1
		if rect := dialog.hourGeometry; uv.Pos(pointer.X, pointer.Y).In(rect) {
			index = (pointer.X - rect.Min.X) / dialog.hourPitch
		}
		switch mouse.(type) {
		case tea.MouseClickMsg:
			if pointer.Button == tea.MouseLeft && index >= 0 {
				dialog.hourPress = &usageHourPress{index: index, modifiers: mod}
			}
		case tea.MouseMotionMsg:
			if pointer.Button == tea.MouseLeft && dialog.hourPress != nil && index >= 0 {
				press := *dialog.hourPress
				press.moved = press.moved || press.index != index
				dialog.hourPress = &press
				if press.moved {
					hidden := dialog.hiddenHours
					// A drag previews its range without touching the query:
					// the report stays put until the release commits, and a
					// release outside the chart commits nothing.
					preview := usageHoursBetween(dialog.hours, press.index+hidden, index+hidden)
					dialog.hourDragPreview = &preview
				}
			}
		case tea.MouseReleaseMsg:
			if pointer.Button == tea.MouseLeft {
				dialog.hourDragPreview = nil
			}
			if pointer.Button == tea.MouseLeft && dialog.hourPress != nil {
				press := *dialog.hourPress
				dialog.hourPress = nil
				combined := mod | press.modifiers
				modifiers = &combined
				if press.moved && index >= 0 {
					hidden := dialog.hiddenHours
					a, b := press.index+hidden, index+hidden
					selected := usageHoursBetween(dialog.hours, a, b)
					dialog.query.HourStartsMs = &selected
					dialog.hourAnchor, dialog.hourCursor = nil, nil
					if a < len(dialog.hours) {
						anchor := dialog.hours[a].StartMs
						dialog.hourAnchor = &anchor
					}
					if b < len(dialog.hours) {
						cursor := dialog.hours[b].StartMs
						dialog.hourCursor = &cursor
					}
					dialog.query.HourStartMs = nil
					dragged = true
				}
			}
		}
	}
	hoursFocused := dialog.form.IsFocused(UsageControlHours)
	rowsFocused := dialog.form.IsFocused(UsageControlRows)
	providersFocused := dialog.form.IsFocused(UsageControlProviders)
	if dialog.form.IsEnabled(UsageControlChanges) {
		kind := dialog.changesKind()
		dialog.form.DeclareWithEnabled(UsageControlChanges, kind, kind.Len > 0)
	}
	result := dialog.form.Handle(event)
	d.lastEventConsumed = result.Consumed
	action := dialog.combo.Route(result.Action)
	if key, ok := event.(tea.KeyPressMsg); ok && usageKeyModifiers(key.Mod) == tea.ModShift &&
		(key.Code == tea.KeyLeft || key.Code == tea.KeyRight) && hoursFocused {
		hidden := dialog.hiddenHours
		count := max(len(dialog.hours)-hidden, 0)
		current := -1
		if dialog.hourCursor != nil {
			current = slices.IndexFunc(dialog.hours[min(hidden, len(dialog.hours)):], func(hour core.HourlyUsage) bool {
				return hour.StartMs == *dialog.hourCursor
			})
		}
		if current < 0 {
			current = max(count-1, 0)
		}
		if dialog.hourAnchor == nil && hidden+current < len(dialog.hours) {
			anchor := dialog.hours[hidden+current].StartMs
			dialog.hourAnchor = &anchor
		}
		next := min(current+1, max(count-1, 0))
		if key.Code == tea.KeyLeft {
			next = max(current-1, 0)
		}
		dialog.form.SetSelected(UsageControlHours, next)
		action = chat.InteractionSelect[UsageControl]{ID: UsageControlHours, Index: next}
	}
	if key, ok := event.(tea.KeyPressMsg); ok && usageKeyModifiers(key.Mod) == 0 &&
		(key.Code == tea.KeyLeft || key.Code == tea.KeyRight || key.Code == tea.KeySpace) && providersFocused {
		dialog.form.Focus(UsageControlProviders)
		action = chat.InteractionActivate[UsageControl]{ID: UsageControlProviders}
	}
	// sessionHasModels reports a session of the loaded report with model
	// rows to disclose.
	sessionHasModels := func(id string) bool {
		if dialog.report == nil || dialog.report.Error != nil {
			return false
		}
		return slices.ContainsFunc(dialog.report.Report.Sessions, func(session core.SessionUsageEstimate) bool {
			return session.SessionID == id && len(session.Models) > 0
		})
	}
	setSessionExpanded := func(id string, expanded bool) {
		sessions := maps.Clone(dialog.expandedSessions)
		if sessions == nil {
			sessions = map[string]struct{}{}
		}
		if expanded {
			sessions[id] = struct{}{}
		} else {
			delete(sessions, id)
		}
		dialog.expandedSessions = sessions
	}
	sessionExpanded := func(id string) bool {
		_, ok := dialog.expandedSessions[id]
		return ok
	}
	if key, ok := event.(tea.KeyPressMsg); ok && usageKeyModifiers(key.Mod) == 0 && rowsFocused &&
		(key.Code == tea.KeyLeft || key.Code == tea.KeyRight || key.Code == tea.KeyEnter || key.Code == tea.KeySpace) &&
		dialog.selectedKey != nil {
		row := *dialog.selectedKey
		id := row.sessionID
		if (row.kind == usageRowSession || row.kind == usageRowModel) && sessionHasModels(id) {
			switch {
			case key.Code == tea.KeyLeft:
				setSessionExpanded(id, false)
				dialog.selectedKey = &UsageRow{kind: usageRowSession, sessionID: id}
			case key.Code == tea.KeyRight:
				setSessionExpanded(id, true)
			case row.kind == usageRowSession:
				// Rust's `!expanded_sessions.remove(&id)` then insert.
				setSessionExpanded(id, !sessionExpanded(id))
			}
		}
		action = nil
	}
	if dragged {
		action = nil
	}
	reload := dragged
	toggleProvider := func(key string) {
		expanded := maps.Clone(dialog.expandedProviders)
		if expanded == nil {
			expanded = map[string]struct{}{}
		}
		if _, ok := expanded[key]; ok {
			delete(expanded, key)
		} else {
			expanded[key] = struct{}{}
		}
		dialog.expandedProviders = expanded
	}
	selectChange := func() {
		index, _ := dialog.form.Selected(UsageControlChanges)
		if dialog.report == nil || dialog.report.Error != nil {
			return
		}
		changes := dialog.report.Report.RoleChanges
		if index < 0 || index >= len(changes) {
			return
		}
		start := core.HourStartMs(changes[index].ChangedAtMs)
		dialog.query.HourStartMs = nil
		var starts []int64
		for _, hour := range dialog.hours {
			if hour.StartMs >= start {
				starts = append(starts, hour.StartMs)
			}
		}
		dialog.query.HourStartsMs, dialog.hourAnchor, dialog.hourCursor = nil, nil, nil
		if len(starts) > 0 {
			selected := core.NewUsageHours(starts...)
			dialog.query.HourStartsMs = &selected
			dialog.hourAnchor = &start
			if len(dialog.hours) > 0 {
				cursor := dialog.hours[len(dialog.hours)-1].StartMs
				dialog.hourCursor = &cursor
			}
		}
		reload = true
	}
	switch action := action.(type) {
	case chat.InteractionCancel[UsageControl]:
		d.CancelModal()
		return DashboardActionNone{}
	case chat.InteractionActivate[UsageControl]:
		switch action.ID {
		case UsageControlClose:
			d.CancelModal()
			return DashboardActionNone{}
		case UsageControlProvider, UsageControlProfile:
			options := dialog.filterOptions(action.ID)
			index := usageFilterIndex(options, dialog.filterValue(action.ID))
			// Reports can refresh while this popup is open. Keep its row
			// indices tied to the choices the user opened it with.
			dialog.popupOptions = slices.Clone(options)
			dialog.combo.Open(action.ID, index)
		case UsageControlHours:
			hadSelection := dialog.query.HourStartsMs != nil
			hadLegacyHour := dialog.query.HourStartMs != nil
			dialog.query.HourStartsMs = nil
			dialog.query.HourStartMs = nil
			reload = hadSelection || hadLegacyHour
			dialog.hourAnchor = nil
			dialog.hourCursor = nil
			dialog.form.SetSelected(UsageControlHours, max(len(dialog.hours)-(dialog.hiddenHours+1), 0))
		case UsageControlChanges:
			selectChange()
		case UsageControlRefresh:
			reload = true
		case UsageControlProviders:
			if index, ok := dialog.form.Selected(UsageControlProviders); ok && index >= 0 && index < len(dialog.providerKeys) {
				if key := dialog.providerKeys[index]; key != nil {
					toggleProvider(*key)
				} else {
					expanded := !dialog.paceExpanded
					if press, ok := event.(tea.KeyPressMsg); ok {
						switch press.Code {
						case tea.KeyLeft:
							expanded = false
						case tea.KeyRight:
							expanded = true
						}
					}
					dialog.paceExpanded = expanded
				}
			}
		case UsageControlSuspended, UsageControlRows:
		}
	case chat.InteractionComboBoxCommit[UsageControl]:
		if action.ID == UsageControlProvider || action.ID == UsageControlProfile {
			if action.Index >= 0 && action.Index < len(dialog.popupOptions) &&
				(action.Index == 0 || slices.Contains(dialog.filterOptions(action.ID)[1:], dialog.popupOptions[action.Index])) {
				var value *string
				if action.Index != 0 {
					choice := dialog.popupOptions[action.Index]
					value = &choice
				}
				switch action.ID {
				case UsageControlProvider:
					dialog.query.Provider = value
					if !dialog.query.IncludesProfile(dialog.query.Profile, dialog.profileProviders) {
						dialog.query.Profile = nil
					}
				case UsageControlProfile:
					dialog.query.Profile = value
				case UsageControlSuspended, UsageControlHours, UsageControlChanges, UsageControlProviders,
					UsageControlRows, UsageControlRefresh, UsageControlClose:
					panic("usage filter control")
				}
				reload = true
			}
		}
	case chat.InteractionSelect[UsageControl]:
		switch action.ID {
		case UsageControlHours:
			if position := dialog.hiddenHours + action.Index; position >= 0 && position < len(dialog.hours) {
				hour := dialog.hours[position].StartMs
				var held tea.KeyMod
				if modifiers != nil {
					held = *modifiers
				}
				shift := held.Contains(tea.ModShift)
				ctrl := held.Contains(tea.ModCtrl)
				// The current selection, or every hour the graph shows.
				current := func() []int64 {
					if dialog.query.HourStartsMs != nil {
						return slices.Clone(*dialog.query.HourStartsMs)
					}
					var every []int64
					for _, bar := range dialog.hours {
						every = append(every, bar.StartMs)
					}
					return every
				}
				release, isRelease := event.(tea.MouseReleaseMsg)
				singleClick := !shift && !ctrl && isRelease && release.Button == tea.MouseLeft &&
					dialog.query.HourStartsMs != nil && len(*dialog.query.HourStartsMs) == 1 &&
					slices.Contains(*dialog.query.HourStartsMs, hour)
				var selected core.UsageHours
				switch {
				case singleClick:
					selected = core.UsageHours{}
				case shift:
					if dialog.hourAnchor == nil {
						anchor := hour
						dialog.hourAnchor = &anchor
					}
					anchor := *dialog.hourAnchor
					var hours []int64
					if ctrl {
						hours = current()
					}
					for _, bar := range dialog.hours {
						if min(anchor, hour) <= bar.StartMs && bar.StartMs <= max(anchor, hour) {
							hours = append(hours, bar.StartMs)
						}
					}
					selected = core.NewUsageHours(hours...)
				case ctrl:
					anchor := hour
					dialog.hourAnchor = &anchor
					hours := core.NewUsageHours(current()...)
					if index := slices.Index(hours, hour); index >= 0 {
						selected = slices.Delete(hours, index, index+1)
					} else {
						selected = core.NewUsageHours(append(hours, hour)...)
					}
				default:
					anchor := hour
					dialog.hourAnchor = &anchor
					selected = core.NewUsageHours(hour)
				}
				cursor := hour
				dialog.hourCursor = &cursor
				dialog.query.HourStartMs = nil
				if len(selected) == 0 {
					dialog.query.HourStartsMs = nil
					dialog.hourAnchor = nil
					dialog.hourCursor = nil
				} else {
					dialog.query.HourStartsMs = &selected
				}
				reload = true
			}
		case UsageControlChanges:
			selectChange()
		case UsageControlRows:
			dialog.selectedKey = nil
			if action.Index >= 0 && action.Index < len(dialog.rowKeys) {
				key := dialog.rowKeys[action.Index]
				dialog.selectedKey = &key
			}
			dialog.selectedRow = action.Index
			if release, ok := event.(tea.MouseReleaseMsg); ok && release.Button == tea.MouseLeft &&
				action.Index >= 0 && action.Index < len(dialog.rowKeys) {
				if row := dialog.rowKeys[action.Index]; row.kind == usageRowSession && sessionHasModels(row.sessionID) {
					setSessionExpanded(row.sessionID, !sessionExpanded(row.sessionID))
				}
			}
		case UsageControlProviders:
			if release, ok := event.(tea.MouseReleaseMsg); ok && release.Button == tea.MouseLeft &&
				action.Index >= 0 && action.Index < len(dialog.providerKeys) {
				if key := dialog.providerKeys[action.Index]; key != nil {
					toggleProvider(*key)
				} else {
					dialog.paceExpanded = !dialog.paceExpanded
				}
			}
		default:
		}
	case chat.InteractionToggle[UsageControl]:
		if action.ID == UsageControlSuspended {
			dialog.query.IncludeSuspended = !dialog.query.IncludeSuspended
			reload = true
		}
	}
	if _, open := dialog.combo.OpenID(); !open {
		dialog.popupOptions = dialog.popupOptions[:0]
	}
	if reload {
		d.usageRequestGeneration++
		dialog.generation = d.usageRequestGeneration
		dialog.report = nil
	}
	d.mode = ModeSessionUsageReport{&dialog}
	return DashboardActionNone{}
}

// dollars is a cost, or `?` when it cannot be known. `+` marks a known cost
// that running or unreported turns may add to.
func dollars(cost core.CostUsdTicks, partial bool) string {
	if cost.Unknown {
		return "?"
	}
	ticks := cost.Ticks
	plus := ""
	if partial {
		plus = "+"
	}
	if ticks > 0 && ticks < 10_000_000 {
		return "<$0.001" + plus
	}
	return fmt.Sprintf("$%.3f%s", float64(ticks)/10_000_000_000.0, plus)
}

// formatTokens is a token count with thousands separators, e.g. `1,100,000`.
func formatTokens(tokens uint64) string {
	digits := strconv.FormatUint(tokens, 10)
	var out strings.Builder
	for index, character := range digits {
		if index > 0 && (len(digits)-index)%3 == 0 {
			out.WriteByte(',')
		}
		out.WriteRune(character)
	}
	return out.String()
}

// sessionTable is the shared column layout of the pinned sessions-table
// header, the session rows, and their model sub-rows, so all three align
// cell for cell. An absent column is nil.
type sessionTable struct {
	session  int
	profile  *int
	est      int
	tokens   *int
	coverage *int
}

const (
	sessionTableMinEst     = 9
	sessionTableMinSession = 16
	sessionTableGap        = 2
)

// sessionTableFor lays the table out for width, with the Est $ and Tokens
// columns as wide as the widest session and role values.
func sessionTableFor(width int, sessions []core.SessionUsageEstimate, roles []core.AgentUsageEstimate) sessionTable {
	est := sessionTableMinEst
	maxTokens := 11
	for index := range sessions {
		session := &sessions[index]
		est = max(est, len(dollars(session.CostUsdTicks, session.IsPartial())))
		maxTokens = max(maxTokens, len(sessionTokens(session)))
		for _, model := range session.Models {
			est = max(est, len(dollars(model.CostUsdTicks, model.UnreportedTurns > 0)))
			if counter, ok := model.Totals["total_tokens"]; ok {
				maxTokens = max(maxTokens, len(formatTokens(counter.Tokens)))
			}
		}
	}
	for _, role := range roles {
		est = max(est, len(dollars(role.CostUsdTicks, rolePartial(role.Models))))
		maxTokens = max(maxTokens, len(roleTokens(role.Models)))
		for _, model := range role.Models {
			est = max(est, len(dollars(model.CostUsdTicks, model.UnreportedTurns > 0)))
			maxTokens = max(maxTokens, len(roleTokens([]core.ModelUsageEstimate{model})))
		}
	}
	fixedWidth := func(profile, tokens, coverage *int) int {
		extra, sum := 0, 0
		for _, width := range []*int{profile, tokens, coverage} {
			if width != nil {
				extra++
				sum += *width
			}
		}
		return est + sum + sessionTableGap*(extra+1)
	}
	fits := func(profile, tokens, coverage *int) bool {
		return max(width-fixedWidth(profile, tokens, coverage), 0) >= sessionTableMinSession
	}
	column := func(width int) *int { return &width }
	var profile, tokens, coverage *int
	switch {
	case width >= 84 && fits(column(12), column(max(maxTokens, 12)), column(18)):
		profile, tokens, coverage = column(12), column(max(maxTokens, 12)), column(18)
	case width >= 72 && fits(column(9), column(maxTokens), column(14)):
		// Standard 80-column terminals keep every column including
		// Coverage.
		profile, tokens, coverage = column(9), column(maxTokens), column(14)
	case width >= 58 && fits(column(9), column(maxTokens), nil):
		profile, tokens = column(9), column(maxTokens)
	}
	return sessionTable{
		session:  max(width-fixedWidth(profile, tokens, coverage), 0),
		profile:  profile,
		est:      est,
		tokens:   tokens,
		coverage: coverage,
	}
}

// tableCell is one cell of the sessions table, truncated to its column and
// padded with cells (not bytes) so wide titles never shift the columns
// after it; right aligns it.
func tableCell(text string, width int, right bool, options Truncate) string {
	text = truncateToCells(text, width, options)
	fill := strings.Repeat(" ", max(width-chat.RawLine(text).Width(), 0))
	if right {
		return fill + text
	}
	return text + fill
}

// tableRow is one row of the unified sessions table, as text and styles
// per column.
type tableRow struct {
	name      string
	nameStyle chat.Style
	restStyle chat.Style
	profile   string
	est       string
	tokens    string
	coverage  string
}

// tableLine is one row of the unified sessions table: header, session, or
// model sub-row. The name cell is plain-truncated so a model row's tree
// indent survives.
func tableLine(table *sessionTable, row tableRow) chat.Line {
	gap := func() chat.Span { return chat.RawSpan(strings.Repeat(" ", sessionTableGap)) }
	spans := []chat.Span{chat.StyledSpan(tableCell(row.name, table.session, false, TruncatePlain), row.nameStyle)}
	if table.profile != nil {
		spans = append(spans, gap(), chat.StyledSpan(tableCell(row.profile, *table.profile, false, TruncatePlain), row.restStyle))
	}
	spans = append(spans, gap(), chat.StyledSpan(tableCell(row.est, table.est, true, TruncatePlain), row.restStyle))
	if table.tokens != nil {
		spans = append(spans, gap(), chat.StyledSpan(tableCell(row.tokens, *table.tokens, true, TruncatePlain), row.restStyle))
	}
	if table.coverage != nil {
		spans = append(spans, gap(), chat.StyledSpan(tableCell(row.coverage, *table.coverage, false, TruncatePlain), row.restStyle))
	}
	return chat.LineFrom(spans...)
}

// tableHeader is the sessions table's pinned header row.
func tableHeader(table *sessionTable) chat.Line {
	return tableLine(table, tableRow{
		name:      l10n.T("Session / Model"),
		nameStyle: chat.Muted(),
		restStyle: chat.Muted(),
		profile:   l10n.T("Profile"),
		est:       l10n.T("Est $"),
		tokens:    l10n.T("Tokens"),
		coverage:  l10n.T("Coverage"),
	})
}

// sessionTokens is the Tokens cell of a session row: the sum of the
// models' `total_tokens`, `+` when any model reported none or has
// unreported turns, `—` when no model reported tokens at all.
func sessionTokens(session *core.SessionUsageEstimate) string {
	total := uint64(0)
	reported, partial := false, session.IsPartial()
	for _, model := range session.Models {
		counter, ok := model.Totals["total_tokens"]
		if !ok {
			partial = true
			continue
		}
		reported = true
		total = core.SaturatingAddUint64(total, counter.Tokens)
		partial = partial || model.UnreportedTurns > 0
	}
	if !reported {
		return "—"
	}
	if partial {
		return formatTokens(total) + "+"
	}
	return formatTokens(total)
}

// roleTokens sums the reported totals and marks incomplete model counters.
func roleTokens(models []core.ModelUsageEstimate) string {
	var total uint64
	reported, partial := false, false
	for _, model := range models {
		counter, ok := model.Totals["total_tokens"]
		if !ok {
			partial = true
			continue
		}
		reported = true
		total = core.SaturatingAddUint64(total, counter.Tokens)
		partial = partial || model.UnreportedTurns > 0
		for _, other := range model.Totals {
			if other.ReportedTurns > counter.ReportedTurns {
				partial = true
			}
		}
	}
	if !reported {
		return "—"
	}
	if partial {
		return formatTokens(total) + "+"
	}
	return formatTokens(total)
}

func rolePartial(models []core.ModelUsageEstimate) bool {
	return slices.ContainsFunc(models, func(model core.ModelUsageEstimate) bool { return model.UnreportedTurns > 0 })
}

// rowNameWithHiddenDetails retains details when their columns do not fit.
func rowNameWithHiddenDetails(table *sessionTable, name, tokens, coverage string) string {
	if table.tokens == nil && tokens != "—" {
		name += " · " + l10n.F("%s tok", tokens)
	}
	if table.coverage == nil && coverage != "" {
		name += " · " + coverage
	}
	return name
}

func roleUsageLines(roles []core.AgentUsageEstimate, table *sessionTable, push func(chat.Line, *UsageRow)) {
	push(chat.StyledLine(l10n.T("Usage by Role"), chat.Title(false)), nil)
	for _, role := range roles {
		tokens := roleTokens(role.Models)
		push(tableLine(table, tableRow{
			name:      rowNameWithHiddenDetails(table, role.Role.Label(), tokens, ""),
			nameStyle: chat.Title(false), est: dollars(role.CostUsdTicks, rolePartial(role.Models)), tokens: tokens,
		}), &UsageRow{kind: usageRowRole, role: role.Role})
		for _, model := range role.Models {
			name := l10n.T("Unknown model")
			if model.Model != nil {
				name = *model.Model
			}
			note := ""
			if model.UnreportedTurns > 0 {
				note = l10n.Count(model.UnreportedTurns, "%d unreported", "%d unreported", model.UnreportedTurns)
			}
			tokens := roleTokens([]core.ModelUsageEstimate{model})
			key := UsageRow{kind: usageRowRoleModel, role: role.Role}
			if model.Model != nil {
				key.model, key.hasModel = *model.Model, true
			}
			push(tableLine(table, tableRow{
				name: rowNameWithHiddenDetails(table, "  "+name, tokens, note), nameStyle: chat.Muted(),
				est: dollars(model.CostUsdTicks, model.UnreportedTurns > 0), tokens: tokens, coverage: note,
			}), &key)
		}
	}
}

// usageProvider is one provider row's accumulated usage.
type usageProvider struct {
	hasUsageBilling bool
	profiles        map[string]struct{}
	quota           []core.ProfileQuotaUsage
	cost            uint64
	unknownCost     bool
	partial         bool
	roles           map[core.UsageAgentRole]*usageRole
}

// usageRole is one role's usage on a provider.
type usageRole struct {
	cost        uint64
	unknownCost bool
	tokens      uint64
	subCost     uint64
	subTokens   uint64
	models      map[string]uint64
	unreported  uint64
}

// usageF64ToU64 is Rust's `f64 as u64`: saturating, with NaN as zero.
func usageF64ToU64(value float64) uint64 {
	switch {
	case math.IsNaN(value) || value <= 0:
		return 0
	case value >= math.MaxUint64:
		return math.MaxUint64
	}
	return uint64(value)
}

// allocations splits total over values in proportion, by largest
// remainder: the parts always sum to total, and ties go to the earlier
// value.
func allocations(values []uint64, total uint64) []uint64 {
	sum := new(big.Int)
	for _, value := range values {
		sum.Add(sum, new(big.Int).SetUint64(value))
	}
	out := make([]uint64, len(values))
	if sum.Sign() == 0 {
		return out
	}
	remainders := make([]*big.Int, len(values))
	for index, value := range values {
		product := new(big.Int).Mul(new(big.Int).SetUint64(value), new(big.Int).SetUint64(total))
		quotient, remainder := new(big.Int).QuoRem(product, sum, new(big.Int))
		// Rust's `as u64` keeps the low 64 bits.
		out[index] = quotient.Uint64()
		remainders[index] = remainder
	}
	order := make([]int, len(values))
	for index := range order {
		order[index] = index
	}
	slices.SortStableFunc(order, func(a, b int) int {
		return cmp.Or(remainders[b].Cmp(remainders[a]), cmp.Compare(a, b))
	})
	allocated := uint64(0)
	for _, part := range out {
		allocated += part
	}
	extra := uint64(0)
	if total > allocated {
		extra = total - allocated
	}
	for _, index := range order[:min(uint64(len(order)), extra)] {
		out[index]++
	}
	return out
}

func measuredSeconds(q core.ProfileQuotaUsage, duration uint64) uint64 {
	if q.CoveredSeconds != nil {
		duration = *q.CoveredSeconds
	}
	if q.ConsumedBasisPoints == nil || duration < 60 {
		return 0
	}
	return duration
}

// pace is the providers' weekly quota pace in percent of the sustainable
// rate, weighted by plan price (equally if a measured price is unknown), and
// whether some of it rests on partial coverage.
func pace(quota []core.ProfileQuotaUsage, duration uint64) (*uint64, bool) {
	equal := false
	for _, q := range quota {
		if measuredSeconds(q, duration) > 0 && q.PlanWeights == nil && (q.MonthlyPriceUsd == nil || *q.MonthlyPriceUsd == 0) {
			equal = true
		}
	}
	weight, sum := 0.0, 0.0
	partial := false
	for _, q := range quota {
		elapsed := measuredSeconds(q, duration)
		if elapsed == 0 {
			partial = true
			continue
		}
		seconds := float64(elapsed)
		used := float64(*q.ConsumedBasisPoints)
		switch {
		case equal:
			weight++
			sum += used / seconds
		case q.PlanWeights != nil:
			weight += q.PlanWeights.PriceSeconds / seconds
			sum += q.PlanWeights.PriceBasisPoints / seconds
		default:
			price := float64(*q.MonthlyPriceUsd)
			weight += price
			sum += float64(price*used) / seconds
		}
		partial = partial || q.Partial || elapsed < duration
	}
	if !(weight > 0.0) {
		return nil, partial
	}
	value := usageF64ToU64(math.Round(float64(sum/weight*604_800) / 100))
	return &value, partial
}

// usageForecastAccount is one account in a forecast: percent left, next
// reset (nil when none is known), and share of the pool.
type usageForecastAccount struct {
	left   float64
	reset  *int64
	weight float64
	// refilled is set once the account's first reset in the simulation
	// has refilled it.
	refilled bool
}

// rustF64Max is f64::max, which ignores a NaN operand.
func rustF64Max(a, b float64) float64 {
	switch {
	case math.IsNaN(a):
		return b
	case math.IsNaN(b):
		return a
	}
	return math.Max(a, b)
}

// rustF64Min is f64::min, which ignores a NaN operand.
func rustF64Min(a, b float64) float64 {
	switch {
	case math.IsNaN(a):
		return b
	case math.IsNaN(b):
		return a
	}
	return math.Min(a, b)
}

// paceUrgency is how much a forecast needs attention: it orders the collapsed
// Weekly Pace summary, and a dry forecast draws as a warning.
type paceUrgency uint8

const (
	paceUrgencyDry paceUrgency = iota
	paceUrgencyTight
	paceUrgencyCalm
)

// forecast says how the week ends at this pace for the accounts' pooled
// balances, each refilled at its own reset, and how urgent that is.
func forecast(pace uint64, projections []usageForecastAccount, now int64) (string, paceUrgency) {
	if pace == 0 {
		return l10n.Tc("pace forecast", "idle"), paceUrgencyCalm
	}
	if len(projections) > 0 {
		totalWeight := 0.0
		for _, projection := range projections {
			totalWeight += projection.weight
		}
		if totalWeight > 0.0 {
			tank := 0.0
			for _, projection := range projections {
				tank += float64(projection.left * projection.weight)
			}
			tank /= totalWeight
			actualUnused := 0.0
			accounts := make([]usageForecastAccount, 0, len(projections))
			for _, projection := range projections {
				var reset *int64
				if projection.reset != nil {
					value := *projection.reset
					reset = &value
				}
				accounts = append(accounts, usageForecastAccount{
					left:   float64(projection.left*projection.weight) / totalWeight,
					reset:  reset,
					weight: projection.weight / totalWeight,
				})
			}
			rate := float64(pace) / 168.0
			end := now + 604_800
			t := float64(now)
			for t < float64(end) {
				for index := range accounts {
					account := &accounts[index]
					for account.reset != nil && float64(*account.reset) <= t {
						if !account.refilled {
							actualUnused += account.left
							account.refilled = true
						}
						account.left = float64(100.0 * account.weight)
						*account.reset += 604_800
					}
				}
				next := end
				for _, account := range accounts {
					if account.reset != nil {
						next = min(next, *account.reset)
					}
				}
				nextAt := float64(min(next, end))
				hours := (nextAt - t) / 3600.0
				for hours > 0.0 {
					activeWeight := 0.0
					for _, account := range accounts {
						if account.left > 1e-9 {
							activeWeight += account.weight
						}
					}
					if activeWeight == 0.0 {
						minutes := usageF64ToU64(math.Ceil((t - float64(now)) / 60.0))
						switch {
						case minutes == 0:
							return l10n.T("dry now"), paceUrgencyDry
						case minutes >= 1440:
							return l10n.F("dry in %dd %dh", minutes/1440, minutes%1440/60), paceUrgencyDry
						}
						return l10n.F("dry in %dh %dm", minutes/60, minutes%60), paceUrgencyDry
					}
					depletion := math.Inf(1)
					for _, account := range accounts {
						if account.left > 1e-9 {
							depletion = rustF64Min(depletion, float64(account.left*activeWeight)/(float64(rate*account.weight)))
						}
					}
					step := rustF64Min(hours, depletion)
					for index := range accounts {
						account := &accounts[index]
						if account.left > 1e-9 {
							account.left = rustF64Max(account.left-float64(float64(rate*account.weight)/activeWeight*step), 0.0)
						}
					}
					t += float64(step * 3600.0)
					hours -= step
				}
				t = nextAt
			}
			for _, account := range accounts {
				if !account.refilled {
					actualUnused += account.left
				}
			}
			unused := min(usageF64ToU64(math.Round(actualUnused)), usageF64ToU64(math.Round(tank)))
			switch {
			case pace > 105:
				return l10n.T("tight · safe 7d"), paceUrgencyTight
			case unused >= 20 || (pace < 80 && unused > 0):
				return l10n.F("slack · ~%d%% unused", unused), paceUrgencyCalm
			}
			return l10n.T("on pace · safe"), paceUrgencyCalm
		}
	}
	switch {
	case pace < 80:
		return l10n.F("slack · ~%d%% unused", 100-pace), paceUrgencyCalm
	case pace <= 105:
		return l10n.T("on pace · safe"), paceUrgencyCalm
	case len(projections) == 0:
		return l10n.T("over pace"), paceUrgencyTight
	}
	return l10n.T("tight · safe 7d"), paceUrgencyTight
}

// meridian is a pace gauge width cells wide whose middle is 100%, filled up
// to pct (capped at 200%); thin draws a role's lighter gauge.
func meridian(pct *uint64, width int, thin bool) string {
	if width == 0 {
		return ""
	}
	if pct == nil {
		return strings.Repeat("┄", width)
	}
	mid := width / 2
	filled := min(int(usageF64ToU64(math.Round(float64(float64(min(*pct, 200))/100.0*float64(mid))))), width-1)
	reach := filled
	if filled >= mid {
		reach++
	}
	var gauge strings.Builder
	for index := range width {
		switch {
		case index == mid:
			switch {
			case thin:
				gauge.WriteRune('┆')
			case *pct > 100:
				gauge.WriteRune('┼')
			default:
				gauge.WriteRune('│')
			}
		case index < reach:
			if thin {
				gauge.WriteRune('─')
			} else {
				gauge.WriteRune('━')
			}
		default:
			gauge.WriteRune('·')
		}
	}
	return gauge.String()
}

// isWeeklyProjection reports a projection of the unscoped weekly window;
// a projection from an older daemon without the flag is judged by its label.
func isWeeklyProjection(projection *core.ProfileQuotaProjection) bool {
	if projection.IsWeeklyWindow != nil {
		return *projection.IsWeeklyWindow
	}
	if projection.IsShortWindow {
		return false
	}
	switch strings.TrimSpace(core.ASCIILowercase(projection.WindowLabel)) {
	case "week", "weekly", "7d":
		return true
	}
	return false
}

// providerRows is the Weekly Pace section: its lines, the provider index
// of each line (nil for a heading or a role), and the provider keys.
func providerRows(dialog *SessionUsageDialog, report *core.SessionUsageReport, width int) ([]chat.Line, []*int, []*string) {
	// Profile providers have nonempty names. Keep synthetic groups separate
	// from configured names, even when their display labels coincide.
	const unattributed = "\x00"
	shown := func(key string) string {
		switch key {
		case "":
			return l10n.T("Unknown")
		case unattributed:
			return l10n.T("Unattributed profile")
		}
		return key
	}
	label := func(id string) string { return report.ProfileProviders[id] }
	providers := map[string]*usageProvider{}
	entry := func(name string) *usageProvider {
		provider, ok := providers[name]
		if !ok {
			provider = &usageProvider{profiles: map[string]struct{}{}, roles: map[core.UsageAgentRole]*usageRole{}}
			providers[name] = provider
		}
		return provider
	}
	for _, q := range report.QuotaUsage {
		provider := entry(label(q.Profile))
		if q.NoAllowance {
			provider.hasUsageBilling = true
			continue
		}
		provider.profiles[q.Profile] = struct{}{}
		provider.quota = append(provider.quota, q)
	}
	keyOf := func(profile *string) string {
		if profile == nil {
			return unattributed
		}
		return label(*profile)
	}
	for index := range report.ProfileUsage {
		usage := &report.ProfileUsage[index]
		provider := entry(keyOf(usage.Profile))
		if !usage.CostUsdTicks.Unknown {
			provider.cost = core.SaturatingAddUint64(provider.cost, usage.CostUsdTicks.Ticks)
		}
		provider.unknownCost = provider.unknownCost || usage.CostUsdTicks.Unknown
		provider.partial = provider.partial || usage.Coverage.IsPartial()
	}
	addRoleUsage := func(profile *string, roleName core.UsageAgentRole, models []core.ModelUsageEstimate) *usageProvider {
		provider := entry(keyOf(profile))
		subscription := false
		if profile != nil {
			_, subscription = provider.profiles[*profile]
		}
		role, ok := provider.roles[roleName]
		if !ok {
			role = &usageRole{models: map[string]uint64{}}
			provider.roles[roleName] = role
		}
		for _, model := range models {
			amount := uint64(0)
			if !model.CostUsdTicks.Unknown {
				amount = model.CostUsdTicks.Ticks
			}
			role.cost = core.SaturatingAddUint64(role.cost, amount)
			role.unknownCost = role.unknownCost || model.CostUsdTicks.Unknown
			tokens := uint64(0)
			if total, ok := model.Totals["total_tokens"]; ok {
				tokens = total.Tokens
			}
			if subscription {
				role.subCost = core.SaturatingAddUint64(role.subCost, amount)
				role.subTokens = core.SaturatingAddUint64(role.subTokens, tokens)
			}
			role.tokens = core.SaturatingAddUint64(role.tokens, tokens)
			name := l10n.T("Unknown model")
			if model.Model != nil {
				name = *model.Model
			}
			role.models[name] = core.SaturatingAddUint64(role.models[name], amount)
			role.unreported += model.UnreportedTurns
		}
		return provider
	}
	for _, usage := range report.ProfileRoleUsage {
		addRoleUsage(usage.Profile, usage.Role, usage.Models)
	}
	for _, usage := range report.InternalUsage {
		profile := usage.Profile
		provider := addRoleUsage(&profile, core.UsageAgentRoleForInternalUse(usage.Purpose), usage.Models)
		provider.unknownCost = provider.unknownCost || usage.CostUsdTicks.Unknown
		if !usage.CostUsdTicks.Unknown {
			provider.cost = core.SaturatingAddUint64(provider.cost, usage.CostUsdTicks.Ticks)
		}
	}
	duration := uint64(0)
	for _, interval := range dialog.query.SelectedIntervals(report.UntilMs) {
		// (end - start).saturating_add(1).max(0)
		span := interval[1] - interval[0]
		if span < math.MaxInt64 {
			span++
		}
		duration += uint64(max(span, 0)) / 1000
	}
	gaugeWidth := 0
	switch {
	case width >= 95:
		gaugeWidth = 25
	case width >= 75:
		gaugeWidth = 17
	}
	scale := ""
	switch gaugeWidth {
	case 25:
		scale = "0%        100%      200%+"
	case 17:
		scale = "0%    100%  200%+"
	}
	// Pace, Tank and Est $ are as wide as the widest of their heading and
	// their values, so a longer heading moves the columns instead of
	// pushing its row out of line.
	paceHeading, tankHeading, estHeading := l10n.T("Pace"), l10n.T("Tank"), l10n.T("Est $")
	paceWidth := max(6, cellWidth(paceHeading), cellWidth(l10n.T("payg")))
	tankWidth := max(9, cellWidth(tankHeading), cellWidth(l10n.F("%.0f%% left", 100.0)))
	estWidth := max(8, cellWidth(estHeading))
	lines := []chat.Line{chat.StyledLine(
		tableCell("▾ "+l10n.T("Weekly Pace"), 26, false, TruncatePlain)+scale+
			" "+tableCell(paceHeading, paceWidth, true, TruncatePlain)+
			" "+tableCell(tankHeading, tankWidth, true, TruncatePlain)+
			" "+tableCell(estHeading, estWidth, true, TruncatePlain)+
			"   "+l10n.T("Forecast / Models"),
		chat.Muted(),
	)}
	heading := 0
	rowMap := []*int{&heading}
	keys := []*string{nil}
	type paceForecast struct {
		name    string
		note    string
		urgency paceUrgency
		style   chat.Style
	}
	var forecasts []paceForecast
	providerKeys := slices.Sorted(maps.Keys(providers))
	slices.SortStableFunc(providerKeys, func(a, b string) int { return strings.Compare(shown(a), shown(b)) })
	for _, name := range providerKeys {
		provider := providers[name]
		index := len(keys)
		providerName := name
		keys = append(keys, &providerName)
		pct, partial := pace(provider.quota, duration)
		// Historical pace includes retired subscriptions. Only forecast
		// from accounts with both a live balance and measured consumption.
		type weeklyProjection struct {
			projection *core.ProfileQuotaProjection
			usage      core.ProfileQuotaUsage
			weight     float64
		}
		var weekly, measured []weeklyProjection
		var liveQuota []core.ProfileQuotaUsage
		for _, q := range provider.quota {
			var projection *core.ProfileQuotaProjection
			for candidate := range report.QuotaProjections {
				p := &report.QuotaProjections[candidate]
				if p.ProfileID == q.Profile && isWeeklyProjection(p) && (projection == nil || len(p.WindowLabel) < len(projection.WindowLabel)) {
					projection = p
				}
			}
			if projection == nil {
				continue
			}
			if current, ok := report.LiveQuotaUsage[q.Profile]; ok {
				q = current
			}
			entry := weeklyProjection{projection, q, 1}
			weekly = append(weekly, entry)
			if measuredSeconds(q, duration) > 0 {
				measured = append(measured, entry)
				liveQuota = append(liveQuota, q)
			}
		}
		forecastPct, _ := pace(liveQuota, duration)
		weightByPrice := func(entries []weeklyProjection) {
			for _, entry := range entries {
				if price := entry.usage.MonthlyPriceUsd; price == nil || *price == 0 {
					return
				}
			}
			for i := range entries {
				entries[i].weight = float64(*entries[i].usage.MonthlyPriceUsd)
			}
		}
		weightByPrice(weekly)
		weightByPrice(measured)
		weight := 0.0
		for _, entry := range weekly {
			weight += entry.weight
		}
		billed := provider.hasUsageBilling && len(provider.quota) == 0
		var tank string
		switch {
		case weight > 0.0:
			left := 0.0
			for _, entry := range weekly {
				left += float64(float64(entry.projection.RemainingPercent) * entry.weight)
			}
			tank = l10n.F("%.0f%% left", left/weight)
		case billed:
			tank = "∞"
		default:
			tank = "?"
		}
		now := int64(core.EpochSeconds())
		var live []usageForecastAccount
		for _, entry := range measured {
			var reset *int64
			if value := entry.projection.ResetsAtEpochSeconds; value != nil && *value > now {
				reset = value
			}
			live = append(live, usageForecastAccount{left: float64(entry.projection.RemainingPercent), reset: reset, weight: entry.weight})
		}
		note, urgency := "", paceUrgencyCalm
		switch {
		case forecastPct != nil:
			note, urgency = forecast(*forecastPct, live, now)
		case billed:
			note = l10n.T("usage-billed")
		default:
			note = l10n.T("unmeasured")
		}
		gauge := meridian(pct, gaugeWidth, false)
		_, expanded := dialog.expandedProviders[name]
		arrow := '▸'
		if expanded {
			arrow = '▾'
		}
		providerCost := core.KnownCost(provider.cost)
		if provider.unknownCost {
			providerCost = core.CostUsdTicks{Unknown: true}
		}
		amount := dollars(providerCost, provider.partial)
		var paceText string
		switch {
		case pct != nil:
			approximate := ""
			if partial {
				approximate = "~"
			}
			paceText = fmt.Sprintf("%s%d%%", approximate, *pct)
		case billed:
			paceText = l10n.T("payg")
		default:
			paceText = "?"
		}
		palette := chat.ThemePalette()
		var color chat.Color
		switch {
		case pct == nil:
			color = palette.Secondary
		case *pct < 80:
			color = chat.PinColor(0)
		case *pct <= 105:
			color = palette.Success
		case *pct <= 130:
			color = palette.Warning
		default:
			color = palette.Error
		}
		// A dry forecast overrides the pace band's "safe" reading:
		// exhaustion is a warning below the error band and an error inside
		// it.
		noteStyle := chat.Actionable()
		if urgency == paceUrgencyDry {
			noteColor := palette.Warning
			if forecastPct != nil && *forecastPct > 130 {
				noteColor = palette.Error
			}
			noteStyle = chat.Style{}.Foreground(noteColor)
		}
		forecasts = append(forecasts, paceForecast{shown(name), note, urgency, noteStyle})
		lines = append(lines, chat.LineFrom(
			chat.StyledSpan(fmt.Sprintf("%c %s ", arrow, tableCell(shown(name), 23, false, TruncatePlain)), chat.Actionable()),
			chat.StyledSpan(gauge, chat.Style{}.Foreground(color)),
			chat.StyledSpan(" "+usageRightAligned(paceText, paceWidth)+" "+usageRightAligned(tank, tankWidth)+
				" "+usageRightAligned(amount, estWidth)+"  ", chat.Actionable()),
			chat.StyledSpan(note, noteStyle),
		))
		providerIndex := index
		rowMap = append(rowMap, &providerIndex)
		if !expanded {
			continue
		}
		roles := slices.SortedFunc(maps.Keys(provider.roles), core.UsageAgentRole.Compare)
		costSum := uint64(0)
		for _, role := range roles {
			costSum += provider.roles[role].cost
		}
		values := make([]uint64, 0, len(roles))
		for _, role := range roles {
			if costSum > 0 {
				values = append(values, provider.roles[role].cost)
			} else {
				values = append(values, provider.roles[role].tokens)
			}
		}
		subCostSum := uint64(0)
		for _, role := range roles {
			subCostSum += provider.roles[role].subCost
		}
		subValues := make([]uint64, 0, len(roles))
		for _, role := range roles {
			if subCostSum > 0 {
				subValues = append(subValues, provider.roles[role].subCost)
			} else {
				subValues = append(subValues, provider.roles[role].subTokens)
			}
		}
		pctOrZero := uint64(0)
		if pct != nil {
			pctOrZero = *pct
		}
		if !slices.ContainsFunc(subValues, func(value uint64) bool { return value != 0 }) && pctOrZero > 0 {
			lines = append(lines, chat.StyledLine(
				fmt.Sprintf("  └─ %s %s %5d%% %s",
					tableCell(l10n.T("External / untracked"), 20, false, TruncatePlain),
					meridian(pct, gaugeWidth, true), pctOrZero, l10n.F("%3d%% share", 100)),
				chat.Muted(),
			))
			rowMap = append(rowMap, nil)
			continue
		}
		shares := allocations(values, 100)
		var paces []uint64
		if pct != nil {
			paces = allocations(subValues, *pct)
		}
		unknownPace := "?"
		if billed {
			unknownPace = l10n.T("payg")
		}
		for i, role := range roles {
			data := provider.roles[role]
			type modelCost struct {
				name string
				cost uint64
			}
			var models []modelCost
			for name, cost := range data.models {
				models = append(models, modelCost{name, cost})
			}
			slices.SortFunc(models, func(a, b modelCost) int {
				return cmp.Or(cmp.Compare(b.cost, a.cost), strings.Compare(a.name, b.name))
			})
			var names []string
			for _, model := range models[:min(len(models), 2)] {
				names = append(names, model.name)
			}
			extra := ""
			if data.unreported > 0 {
				extra = " · " + l10n.Count(data.unreported, "%d unreported", "%d unreported", data.unreported)
			}
			branch := "├─"
			if i+1 == len(roles) {
				branch = "└─"
			}
			roleCost := core.KnownCost(data.cost)
			if data.unknownCost {
				roleCost = core.CostUsdTicks{Unknown: true}
			}
			var rolePace *uint64
			paceCell := usageRightAligned(unknownPace, 6)
			if paces != nil {
				value := paces[i]
				rolePace = &value
				paceCell = fmt.Sprintf("%5d%%", value)
			}
			lines = append(lines, chat.StyledLine(
				fmt.Sprintf("  %s %s %s %s %s %8s  %s%s",
					branch,
					tableCell(role.Label(), 20, false, TruncatePlain),
					meridian(rolePace, gaugeWidth, true),
					paceCell,
					l10n.F("%3d%% share", shares[i]),
					dollars(roleCost, data.unreported > 0),
					strings.Join(names, ", "),
					extra,
				),
				chat.Muted(),
			))
			rowMap = append(rowMap, nil)
		}
	}
	if !dialog.paceExpanded {
		slices.SortStableFunc(forecasts, func(a, b paceForecast) int {
			return cmp.Or(cmp.Compare(a.urgency, b.urgency), strings.Compare(a.name, b.name))
		})
		type styledText struct {
			text  string
			style chat.Style
		}
		parts := []styledText{{"▸ " + l10n.T("Weekly Pace") + " · ", chat.Actionable()}}
		if len(forecasts) == 0 {
			parts = append(parts, styledText{l10n.T("Forecast: none"), chat.Muted()})
		} else {
			parts = append(parts, styledText{l10n.T("Forecast: "), chat.Muted()})
			for i, entry := range forecasts {
				if i > 0 {
					parts = append(parts, styledText{", ", chat.Muted()})
				}
				parts = append(parts, styledText{entry.name + " " + entry.note, entry.style})
			}
		}
		remaining := width
		spans := make([]chat.Span, 0, len(parts))
		for _, part := range parts {
			text := truncateToCells(part.text, remaining, TruncatePlain)
			remaining = max(remaining-chat.RawLine(text).Width(), 0)
			spans = append(spans, chat.StyledSpan(text, part.style))
		}
		return []chat.Line{chat.LineFrom(spans...)}, []*int{&heading}, []*string{nil}
	}
	return lines, rowMap, keys
}

// usageRightAligned is text padded on the left to width cells; text wider
// than that is left whole.
func usageRightAligned(text string, width int) string {
	return strings.Repeat(" ", max(width-cellWidth(text), 0)) + text
}

// usageHourStart is when a selected hour starts, as `Mon Jan 2 15:04` in
// English.
func usageHourStart(at time.Time) string {
	return core.FormatDisplayTime(at, "Mon Jan 2 15:04")
}

// usageBoolKey orders false before true, as Rust's bool does.
func usageBoolKey(value bool) int {
	if value {
		return 1
	}
	return 0
}

// usageCheckboxRow is the row of the "Include suspended sessions" checkbox
// below the filters: a short terminal drops the blank line between them,
// unless the filters are stacked.
func usageCheckboxRow(compact, stacked bool) int {
	if compact && !stacked {
		return 1
	}
	return 2
}

// sessionUsageReportRender is the module's render (named apart from
// render.go's).
func sessionUsageReportRender(frame *chat.Frame, area uv.Rectangle, dialog *SessionUsageDialog, surfaces *chat.FrameSurfaces) {
	popup := centeredModal(frame, surfaces, 110, 34, area)
	inner := chat.RectInner(popup, chat.Margin{Horizontal: 1, Vertical: 1})
	form := &dialog.form
	form.BeginFrame()
	title := dismissibleModalTitle(&form.Form, popup, l10n.T("Usage Dashboard"), chat.Title(true), true)
	modal := chat.Modal().WithTitle(title)
	renderModal := func(rowsArea uv.Rectangle) {
		var failure chat.Paragraph
		failureRows := 0
		if dialog.report != nil && dialog.report.Error != nil {
			failure = chat.NewParagraph(chat.RawText(l10n.F("Usage load failed: %s\nUse Refresh to retry.", *dialog.report.Error))).
				WithWrap(chat.Wrap{Trim: false}).
				WithStyle(chat.Muted())
			failureRows = failure.LineCount(max(rowsArea.Dx(), 1))
		}
		viewport := renderScrollingModal(frame, form, popup, modal, rowsArea, failureRows, nil)
		if dialog.report == nil {
			frame.RenderWidget(chat.NewParagraph(chat.RawText(l10n.T("Loading usage…"))).WithStyle(chat.Muted()), rowsArea)
		} else if dialog.report.Error != nil {
			renderViewportText(frame, viewport, failure, 0, failureRows)
		}
	}
	renderActions := func() {
		if inner.Dy() == 0 {
			return
		}
		form.RenderActions(
			frame,
			uv.Rect(inner.Min.X, inner.Max.Y-1, inner.Dx(), 1),
			[]chat.ButtonSpec[UsageControl]{
				{ID: UsageControlRefresh, Label: l10n.T("Refresh"), Enabled: true},
				{ID: UsageControlClose, Label: l10n.T("Close"), Enabled: true},
			},
		)
	}
	// The compact dashboard needs two filter rows (three when stacked),
	// three chart rows, the total, a result row and two footer rows.
	stacked := inner.Dx() < 32
	if inner.Dy() < usageCheckboxRow(true, stacked)+8 {
		dialog.combo = chat.ComboBoxState[UsageControl]{}
		dialog.popupOptions = nil
		dialog.hourGeometry = uv.Rectangle{}
		dialog.hourPress = nil
		dialog.hourDragPreview = nil
		dialog.providerKeys = nil
		rowsArea := uv.Rect(inner.Min.X, inner.Min.Y, inner.Dx(), max(inner.Dy()-1, 0))
		renderModal(rowsArea)
		if dialog.report != nil && dialog.report.Error == nil {
			renderUsageSessions(frame, rowsArea, dialog)
		}
		renderActions()
		form.EndFrame(UsageControlClose)
		return
	}
	// A short terminal drops the blank lines between the controls.
	compact := inner.Dy() < 14
	ifCompact := func(compactValue, roomy int) int {
		if compact {
			return compactValue
		}
		return roomy
	}
	providerWidth := inner.Dx()
	profileOffset := 0
	if !stacked {
		providerWidth = min(inner.Dx()/2, 31)
		profileOffset = providerWidth
	}
	profileY := inner.Min.Y
	if stacked {
		profileY++
	}
	type usageFilter struct {
		control  UsageControl
		label    string
		labelAt  uv.Rectangle
		field    uv.Rectangle
		options  []string
		value    string
		selected int
		expanded bool
	}
	var filters []usageFilter
	for _, filter := range []struct {
		control UsageControl
		label   string
		x       int
		y       int
		width   int
	}{
		{UsageControlProvider, l10n.T("Provider"), inner.Min.X, inner.Min.Y, providerWidth},
		{UsageControlProfile, l10n.T("Profile"), inner.Min.X + profileOffset, profileY, inner.Dx() - profileOffset},
	} {
		expanded := dialog.combo.IsOpen(filter.control)
		options := dialog.filterOptions(filter.control)
		if expanded {
			options = dialog.popupOptions
		}
		value := dialog.filterValue(filter.control)
		selected := dialog.combo.Selection(filter.control, usageFilterIndex(options, value))
		form.Declare(filter.control, chat.ControlKindComboBox{
			Identity: chat.ListKeys(options...),
			Len:      len(options),
			Selected: selected,
			Expanded: expanded,
		})
		labelWidth := min(cellWidth(filter.label)+1, filter.width)
		labelAt := uv.Rect(filter.x, filter.y, labelWidth, 1)
		trailing := 1
		if stacked {
			trailing = 0
		}
		field := uv.Rect(
			filter.x+labelWidth,
			filter.y,
			min(max(filter.width-labelWidth-trailing, 0), 40),
			1,
		)
		shown := l10n.Tc("usage filter", "All")
		if value != nil {
			shown = *value
		}
		filters = append(filters, usageFilter{filter.control, filter.label, labelAt, field, options, shown, selected, expanded})
	}
	window := l10n.T("last 24 clock hours")
	switch hours := dialog.query.HourStartsMs; {
	case hours == nil:
	case len(*hours) == 0:
		window = l10n.T("last 24 clock hours")
	case len(*hours) > 1:
		window = l10n.Count(len(*hours), "%d hour selected", "%d hours selected", len(*hours))
	default:
		ms := (*hours)[0]
		zone := func(ms int64) time.Time { return time.UnixMilli(ms).In(displayZone()) }
		window = fmt.Sprintf("%s–%s", usageHourStart(zone(ms)), zone(ms+core.HourMs).Format("15:04"))
	}
	// A short terminal keeps the rows and drops the graph.
	barRows := 2
	switch {
	case inner.Dy() >= 24:
		barRows = 5
	case compact:
		barRows = 1
	}
	headerHeight := 5
	if compact {
		headerHeight = 3
		if stacked {
			headerHeight++
		}
	}
	// The chart label row occupies one of these rows; normal mode adds a
	// gap.
	var changes []core.RoleAssignmentChange
	if dialog.report != nil && dialog.report.Error == nil {
		changes = dialog.report.Report.RoleChanges
	}
	rowGap := ifCompact(2, 3)
	hints := []string{
		l10n.T("Click/←→ hour · Ctrl toggle · Shift range · Ctrl+Shift add · Enter all"),
		l10n.T("Sub-agents included · profile filters turns · + partial · ░ unpriced · base rates"),
	}
	shownHints := hints[ifCompact(1, 0):]
	footerHeight := len(shownHints) + 1
	var providerLines []chat.Line
	var providerMap []*int
	var providerKeys []*string
	if dialog.report != nil && dialog.report.Error == nil {
		providerLines, providerMap, providerKeys = providerRows(dialog, &dialog.report.Report, inner.Dx())
	}
	// Reserve a result row before allocating space for changes and providers.
	baseSummaryBudget := max(inner.Dy()-(headerHeight+barRows+rowGap+footerHeight+1), 0)
	changesHeight := 0
	if !compact && len(changes) > 0 && baseSummaryBudget >= 2 {
		changesHeight = min(len(changes)+1, 4, baseSummaryBudget)
		baseSummaryBudget -= changesHeight
	}
	minPaceRows := min(len(providerLines), 2)
	sectionGap := 0
	if !compact && baseSummaryBudget >= minPaceRows+2 {
		sectionGap = 1
	}
	summaryBudget := max(baseSummaryBudget-2*sectionGap, 0)
	providerHeight := min(len(providerLines), summaryBudget)
	chartY := inner.Min.Y + headerHeight - 1
	changesY := chartY + barRows + rowGap
	totalY := changesY + changesHeight
	providerY := totalY + 1 + sectionGap
	providerCount := len(providerKeys)
	dialog.providerKeys = providerKeys
	rowsY := totalY + 1
	if providerHeight > 0 {
		rowsY = providerY + providerHeight + sectionGap
	}
	rowsArea := uv.Rect(inner.Min.X, rowsY, inner.Dx(), max(inner.Max.Y-(rowsY+footerHeight), 0))
	renderModal(rowsArea)
	for _, filter := range filters {
		frame.RenderWidget(chat.NewParagraph(chat.RawText(filter.label)), filter.labelAt)
	}
	chat.CheckboxRender(
		frame,
		uv.Rect(inner.Min.X, inner.Min.Y+usageCheckboxRow(compact, stacked), inner.Dx(), 1),
		l10n.T("Include suspended sessions"),
		dialog.query.IncludeSuspended,
		true,
		&form.Form,
		UsageControlSuspended,
	)
	renderHourChart(frame, uv.Rect(inner.Min.X, chartY, inner.Dx(), barRows+2), dialog, barRows, form)
	if changesHeight > 0 {
		frame.RenderWidget(
			chat.NewParagraph(chat.RawText(l10n.T("Role changes on timeline"))).WithStyle(chat.Title(false)),
			uv.Rect(inner.Min.X, changesY, inner.Dx(), 1),
		)
		lines := make([]chat.Line, 0, len(changes))
		rowMap := make([]*int, 0, len(changes))
		for index, change := range changes {
			local := time.UnixMilli(change.ChangedAtMs).In(displayZone())
			lines = append(lines, chat.RawLine(fmt.Sprintf("%c %s  %s", changeBadge(index), local.Format("15:04"), change.Summary)))
			row := index
			rowMap = append(rowMap, &row)
		}
		kind := dialog.changesKind()
		chat.ChoiceListRenderWithRows(
			frame,
			uv.Rect(inner.Min.X, changesY+1, inner.Dx(), changesHeight-1),
			lines,
			kind.Selected,
			kind.Identity,
			rowMap,
			nil,
			&form.Form,
			UsageControlChanges,
		)
	}
	if providerHeight > 0 {
		selected, _ := form.Selected(UsageControlProviders)
		selected = min(selected, max(providerCount-1, 0))
		chat.ChoiceListRenderWithRows(
			frame,
			uv.Rect(inner.Min.X, providerY, inner.Dx(), providerHeight),
			providerLines,
			selected,
			chat.ListKeysOf(providerKeys, func(k *string) string {
				if k == nil {
					return ""
				}
				return "provider:" + *k
			}),
			providerMap,
			nil,
			&form.Form,
			UsageControlProviders,
		)
	}
	if dialog.report != nil && dialog.report.Error == nil {
		report := &dialog.report.Report
		partial := false
		for index := range report.Sessions {
			if report.Sessions[index].IsPartial() {
				partial = true
				break
			}
		}
		frame.RenderWidget(
			chat.NewParagraph(chat.RawText(l10n.F("Total %s · %s · estimated API USD", dollars(report.CostUsdTicks, partial), window))),
			uv.Rect(inner.Min.X, totalY, inner.Dx(), 1),
		)
		renderUsageSessions(frame, rowsArea, dialog)
	}
	for row := range shownHints {
		hint := shownHints[len(shownHints)-1-row]
		frame.RenderWidget(
			chat.NewParagraph(chat.RawText(hint)).WithStyle(chat.Muted()),
			uv.Rect(inner.Min.X, inner.Max.Y-2-row, inner.Dx(), 1),
		)
	}
	renderActions()
	// Draw the open menu last, including over the other field when stacked.
	slices.SortStableFunc(filters, func(a, b usageFilter) int {
		return cmp.Compare(usageBoolKey(a.expanded), usageBoolKey(b.expanded))
	})
	for _, filter := range filters {
		options := make([]chat.Line, len(filter.options))
		for index, option := range filter.options {
			options[index] = chat.RawLine(option)
		}
		chat.ComboBoxRender(
			frame,
			area,
			filter.field,
			filter.value,
			options,
			filter.selected,
			chat.ListKeys(filter.options...),
			filter.expanded,
			true,
			filter.label,
			chat.PopupSideBelow,
			chat.ComboBoxDefaultMaxVisibleRows,
			&form.Form,
			filter.control,
		)
	}
	form.EndFrame(UsageControlClose)
}

func renderUsageSessions(frame *chat.Frame, rowsArea uv.Rectangle, dialog *SessionUsageDialog) {
	form := &dialog.form
	report := &dialog.report.Report
	if len(report.Sessions) == 0 {
		frame.RenderWidget(
			chat.NewParagraph(chat.RawText(l10n.T("No sessions match these filters."))).WithStyle(chat.Muted()),
			rowsArea,
		)
		return
	}
	table := sessionTableFor(rowsArea.Dx(), report.Sessions, report.AgentUsage)
	// The column header is pinned above the list; only the role, session
	// and model rows scroll under it. A one-row area keeps the row and
	// drops the header.
	listArea := rowsArea
	if rowsArea.Dy() >= 2 {
		frame.RenderWidget(
			chat.NewParagraph(chat.TextFrom(tableHeader(&table))),
			uv.Rect(rowsArea.Min.X, rowsArea.Min.Y, rowsArea.Dx(), 1),
		)
		listArea = uv.Rect(rowsArea.Min.X, rowsArea.Min.Y+1, rowsArea.Dx(), rowsArea.Dy()-1)
	}
	var lines []chat.Line
	var rowMap []*int
	dialog.rowKeys = dialog.rowKeys[:0]
	pushRow := func(line chat.Line, key *UsageRow) {
		lines = append(lines, line)
		if key == nil {
			rowMap = append(rowMap, nil)
			return
		}
		index := len(dialog.rowKeys)
		rowMap = append(rowMap, &index)
		dialog.rowKeys = append(dialog.rowKeys, *key)
	}
	if len(report.AgentUsage) > 0 {
		roleUsageLines(report.AgentUsage, &table, pushRow)
	}
	for index := range report.Sessions {
		session := &report.Sessions[index]
		coverage := l10n.F("%d sub · %d/%d",
			session.SubagentCount,
			session.Coverage.FullTurnReports,
			session.Coverage.RecordedTurns)
		if session.Coverage.UnfinishedTurns > 0 {
			coverage += fmt.Sprintf(" +%d", session.Coverage.UnfinishedTurns)
		}
		_, expanded := dialog.expandedSessions[session.SessionID]
		disclosure := "▸"
		switch {
		case len(session.Models) == 0:
			disclosure = " "
		case expanded:
			disclosure = "▾"
		}
		title := disclosure + " " + session.Title
		if table.profile == nil {
			title += fmt.Sprintf(" [%s]", session.Profile)
		}
		if session.Suspended {
			title += " " + l10n.T("[suspended]")
		}
		if table.coverage == nil {
			title += " · " + coverage
		}
		// The title carries the suspended marker at its end; when
		// truncation cut it off, the coverage column keeps it visible.
		cut := cellWidth(title) > table.session
		title = tableCell(title, table.session, false, TruncatePlain)
		if session.Suspended && table.coverage != nil && cut {
			coverage += " · " + l10n.T("susp")
		}
		pushRow(tableLine(&table, tableRow{
			name:      title,
			nameStyle: chat.Title(false),
			restStyle: chat.Style{},
			profile:   session.Profile,
			est:       dollars(session.CostUsdTicks, session.IsPartial()),
			tokens:    sessionTokens(session),
			coverage:  coverage,
		}), &UsageRow{kind: usageRowSession, sessionID: session.SessionID})
		for modelIndex, model := range session.Models {
			if !expanded {
				break
			}
			branch := "  ├─ "
			if modelIndex+1 == len(session.Models) {
				branch = "  └─ "
			}
			name := l10n.T("Unknown model")
			if model.Model != nil {
				name = *model.Model
			}
			tokens := "—"
			if counter, ok := model.Totals["total_tokens"]; ok {
				tokens = formatTokens(counter.Tokens)
			}
			unreported := ""
			if model.UnreportedTurns > 0 {
				unreported = l10n.Count(model.UnreportedTurns, "%d unreported", "%d unreported", model.UnreportedTurns)
			}
			name = rowNameWithHiddenDetails(&table, branch+name, tokens, unreported)
			key := UsageRow{kind: usageRowModel, sessionID: session.SessionID}
			if model.Model != nil {
				key.model, key.hasModel = *model.Model, true
			}
			pushRow(tableLine(&table, tableRow{
				name:      name,
				nameStyle: chat.Muted(),
				restStyle: chat.Style{},
				profile:   "",
				est:       dollars(model.CostUsdTicks, model.UnreportedTurns > 0),
				tokens:    tokens,
				coverage:  unreported,
			}), &key)
		}
	}
	selected := -1
	if dialog.selectedKey != nil {
		selected = slices.Index(dialog.rowKeys, *dialog.selectedKey)
	}
	if selected < 0 {
		selected = min(dialog.selectedRow, max(len(dialog.rowKeys)-1, 0))
	}
	dialog.selectedRow = selected
	dialog.selectedKey = nil
	if selected < len(dialog.rowKeys) {
		key := dialog.rowKeys[selected]
		dialog.selectedKey = &key
	}
	chat.ChoiceListRenderWithRows(frame, listArea, lines, selected, chat.ListKeysOf(dialog.rowKeys, func(k UsageRow) string { return fmt.Sprintf("%#v", k) }), rowMap, nil, &form.Form, UsageControlRows)
}

// axisTopDollars is the graph's top value: the next 1, 2, or 5 times a
// power of ten above the tallest bar, in dollars, so the axis labels read
// cleanly.
func axisTopDollars(maxTicks uint64) float64 {
	dollars := float64(maxTicks) / 10_000_000_000.0
	if dollars <= 0.0 {
		return 1.0
	}
	magnitude := math.Pow(10, math.Floor(math.Log10(dollars)))
	for _, step := range []float64{1.0, 2.0, 5.0, 10.0} {
		if top := float64(step * magnitude); top >= dollars*0.999_999 {
			return top
		}
	}
	return float64(10.0 * magnitude)
}

func axisLabel(dollars float64) string {
	if dollars <= 0.0 {
		return "$0"
	}
	// Keep two significant digits below a cent so tiny costs do not read $0.
	places := min(max(int(max(math.Ceil(-math.Log10(dollars)), 0.0))+1, 3), 12)
	text := strconv.FormatFloat(dollars, 'f', places, 64)
	return "$" + strings.TrimRight(strings.TrimRight(text, "0"), ".")
}

// changeBadge is the circled number that marks a role change on the
// timeline and in its list.
func changeBadge(index int) rune {
	badges := []rune{'①', '②', '③', '④', '⑤', '⑥', '⑦', '⑧', '⑨'}
	if index < len(badges) {
		return badges[index]
	}
	return '*'
}

// renderHourChart draws one bar per hour in the report, tallest at the axis
// top. Each is a column of the Hours control, so a click or arrow selects
// that hour.
func renderHourChart(frame *chat.Frame, area uv.Rectangle, dialog *SessionUsageDialog, barRows int, form *chat.Dialog[UsageControl]) {
	blocks := [8]rune{'▁', '▂', '▃', '▄', '▅', '▆', '▇', '█'}
	maxTicks := uint64(0)
	for _, hour := range dialog.hours {
		maxTicks = max(maxTicks, hour.KnownCostUsdTicks)
	}
	top := axisTopDollars(maxTicks)
	labels := []string{axisLabel(top), axisLabel(top / 2.0), "$0"}
	gutter := 0
	for _, label := range labels {
		gutter = max(gutter, len(label))
	}
	gutter++
	available := max(area.Dx()-gutter, 0)
	// Draw the newest hours that fit. Bars have a one-cell gap when there is
	// room; at 24 columns they touch, and only below that are hours dropped.
	pitch := max(available/max(len(dialog.hours), 1), 1)
	shown := min(len(dialog.hours), available/pitch)
	hidden := len(dialog.hours) - shown
	if hidden != dialog.hiddenHours {
		dialog.hourPress = nil
		dialog.hourDragPreview = nil
	}
	dialog.hiddenHours = hidden
	hours := dialog.hours[hidden:]
	highlighted := dialog.hourDragPreview
	if highlighted == nil {
		highlighted = dialog.query.HourStartsMs
	}
	selected := func(hour core.HourlyUsage) bool {
		return highlighted != nil && slices.Contains(*highlighted, hour.StartMs)
	}
	cursor := -1
	if dialog.hourCursor != nil {
		cursor = slices.IndexFunc(hours, func(hour core.HourlyUsage) bool { return hour.StartMs == *dialog.hourCursor })
	}
	if cursor < 0 {
		cursor = max(len(hours)-1, 0)
	}
	focused := form.IsFocused(UsageControlHours)
	eighths := func(hour core.HourlyUsage) int {
		if hour.KnownCostUsdTicks == 0 {
			// Usage with no known price still marks the hour.
			if hour.HasUnknownCost {
				return 1
			}
			return 0
		}
		full := float64(float64(barRows) * 8.0)
		scaled := float64(float64(hour.KnownCostUsdTicks) / 10_000_000_000.0 / top * full)
		rounded := math.Round(scaled)
		if math.IsNaN(rounded) {
			rounded = 0
		}
		// Rust's `as u16` saturates.
		return min(max(int(min(max(rounded, 0), math.MaxUint16)), 1), barRows*8)
	}
	barWidth := max(pitch-1, 1)
	var lines []chat.Line
	for row := range barRows {
		axis := -1
		switch {
		case row == 0:
			axis = 0
		case row == barRows-1:
			axis = 2
		case row == barRows/2:
			axis = 1
		}
		label := ""
		if axis >= 0 {
			label = labels[axis]
		}
		spans := []chat.Span{chat.StyledSpan(fmt.Sprintf("%*s ", gutter-1, label), chat.Muted())}
		levelBelow := (barRows - 1 - row) * 8
		for _, hour := range hours {
			level := min(max(eighths(hour)-levelBelow, 0), 8)
			glyph := ' '
			switch {
			case level == 0:
			case hour.HasUnknownCost:
				glyph = '░'
			default:
				glyph = blocks[level-1]
			}
			style := chat.Actionable()
			if selected(hour) {
				style = chat.ActiveControl()
			}
			spans = append(spans, chat.StyledSpan(strings.Repeat(string(glyph), barWidth), style))
			if pitch > 1 {
				spans = append(spans, chat.RawSpan(" "))
			}
		}
		lines = append(lines, chat.LineFrom(spans...))
	}
	var changes []core.RoleAssignmentChange
	if dialog.report != nil && dialog.report.Error == nil {
		changes = dialog.report.Report.RoleChanges
	}
	axisRow := []chat.Span{chat.RawSpan(strings.Repeat(" ", gutter))}
	for _, hour := range hours {
		var marker strings.Builder
		for index, change := range changes {
			if core.HourStartMs(change.ChangedAtMs) == hour.StartMs {
				fmt.Fprintf(&marker, "▲%c", changeBadge(index))
			}
		}
		text := truncateToCells(marker.String(), pitch, TruncatePlain)
		remaining := max(pitch-chat.RawLine(text).Width(), 0)
		axisRow = append(axisRow, chat.StyledSpan(text, chat.Style{}.Foreground(chat.PinColor(5))))
		rule, style := "─", chat.Muted()
		if selected(hour) {
			rule, style = "━", chat.ActiveControl()
		}
		axisRow = append(axisRow, chat.StyledSpan(strings.Repeat(rule, remaining), style))
	}
	lines = append(lines, chat.LineFrom(axisRow...))
	// A two-digit hour needs two cells; with one-cell bars, label every
	// other bar.
	stride := 1
	if barWidth < 2 {
		stride = (3 + pitch - 1) / pitch
	}
	labelWidth := pitch * stride
	labelRow := []chat.Span{chat.RawSpan(strings.Repeat(" ", gutter))}
	for index := 0; index < len(hours); index += stride {
		local := time.UnixMilli(hours[index].StartMs).In(displayZone())
		covers := func(bar int) bool { return bar >= 0 && bar >= index && bar < index+stride }
		style := chat.Muted()
		if slices.ContainsFunc(hours[index:min(index+stride, len(hours))], selected) {
			style = chat.ActiveControl()
		}
		if focused && covers(cursor) {
			style = style.Underlined()
		}
		labelRow = append(labelRow, chat.StyledSpan(fmt.Sprintf("%-*s", labelWidth, local.Format("15")), style))
	}
	lines = append(lines, chat.LineFrom(labelRow...))
	frame.RenderWidget(chat.NewParagraph(chat.TextFrom(lines...)), area)
	columns := make([][2]int, shown)
	for index := range shown {
		start := area.Min.X + gutter + index*pitch
		columns[index] = [2]int{start, start + pitch}
	}
	dialog.hourGeometry = uv.Rect(area.Min.X+gutter, area.Min.Y, shown*pitch, barRows)
	dialog.hourPitch = pitch
	form.RegisterColumns(
		UsageControlHours,
		uv.Rect(area.Min.X+gutter, area.Min.Y, shown*pitch, area.Dy()),
		cursor,
		usageHourIdentity(hours),
		columns,
		shown > 0,
	)
}

func (d *SessionUsageDialog) changesKind() chat.ControlKindChoiceList {
	if d.report == nil || d.report.Error != nil {
		return chat.ControlKindChoiceList{}
	}
	changes := d.report.Report.RoleChanges
	selected, _ := d.form.Selected(UsageControlChanges)
	return chat.ControlKindChoiceList{
		Len:      len(changes),
		Selected: min(selected, max(len(changes)-1, 0)),
		Identity: chat.ListKeysOf(changes, func(c core.RoleAssignmentChange) string {
			return fmt.Sprintf("%d:%d", c.ID, c.ChangedAtMs)
		}),
	}
}

func usageHourIdentity(hours []core.HourlyUsage) chat.ListIdentity {
	return chat.ListKeysOf(hours, func(h core.HourlyUsage) string { return strconv.FormatInt(h.StartMs, 10) })
}
