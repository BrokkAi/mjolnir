// Port of mj-tui/src/session_usage_report.rs.

// Profiles' cancellable, read-only API cost comparison.

package tui

import (
	"cmp"
	"fmt"
	"maps"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"
	uv "github.com/charmbracelet/ultraviolet"

	"github.com/BrokkAi/mjolnir/go/internal/chat"
	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// UsageControl is a control of the usage dialog.
type UsageControl int

const (
	UsageControlProfile UsageControl = iota
	UsageControlSuspended
	// UsageControlHours is the hourly bar graph; its columns are the
	// selectable hours.
	UsageControlHours
	UsageControlRows
	UsageControlRefresh
	UsageControlClose
)

// usageRowKind says which of Rust's UsageRow variants a UsageRow is.
type usageRowKind int

const (
	usageRowRole usageRowKind = iota
	usageRowModelTotal
	usageRowSession
	usageRowModel
	usageRowCoverage
)

// UsageRow identifies one selectable row of the report, so the selection
// survives a reload: Role(role), ModelTotal(role, model), Session(id),
// Model(id, model), or Coverage(id). It is comparable with ==; an absent
// model is hasModel false.
type UsageRow struct {
	kind      usageRowKind
	role      core.UsageAgentRole
	sessionID string
	model     string
	hasModel  bool
}

// SessionUsageResult is the dialog's `Result<SessionUsageReport, String>`:
// Error is set for Err.
type SessionUsageResult struct {
	Report core.SessionUsageReport
	Error  *string
}

// SessionUsageDialog is the usage-by-session dialog.
type SessionUsageDialog struct {
	generation uint64
	query      core.SessionUsageQuery
	// report is nil while a read is in flight.
	report   *SessionUsageResult
	profiles []string
	// hours are the latest bars, kept while a new read is in flight so the
	// graph the user clicked stays on screen.
	hours []core.HourlyUsage
	// hiddenHours is how many of the oldest hours the last frame had no room
	// to draw.
	hiddenHours int
	// hourAnchor is where a Shift range starts; hourCursor is the bar the
	// last hour selection went to.
	hourAnchor  *int64
	hourCursor  *int64
	selectedKey *UsageRow
	rowKeys     []UsageRow
	selectedRow int
	combo       chat.ComboBoxState[UsageControl]
	form        chat.Dialog[UsageControl]
}

func (d *DashboardState) beginSessionUsageReport(profile *string) {
	d.usageRequestGeneration++
	form := chat.NewDialog[UsageControl]()
	form.Focus(UsageControlProfile)
	d.mode = ModeSessionUsageReport{&SessionUsageDialog{
		generation: d.usageRequestGeneration,
		query:      core.SessionUsageQuery{Profile: profile},
		profiles:   slices.Sorted(maps.Keys(d.config.Get().Profiles)),
		form:       form,
	}}
}

// SessionUsageRequest is the identity the terminal task owner uses to cancel
// obsolete reads, while the dialog is open.
func (d *DashboardState) SessionUsageRequest() (uint64, core.SessionUsageQuery, bool) {
	dialog, ok := d.mode.(ModeSessionUsageReport)
	if !ok {
		return 0, core.SessionUsageQuery{}, false
	}
	return dialog.generation, usageCloneQuery(dialog.query), true
}

// usageCloneQuery is SessionUsageQuery's Clone: the copy shares no pointer
// with the dialog's query.
func usageCloneQuery(query core.SessionUsageQuery) core.SessionUsageQuery {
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
		d.SetFailureNotice(fmt.Sprintf("Usage by session: %s", err))
	}
	dialog, ok := d.mode.(ModeSessionUsageReport)
	if !ok {
		return
	}
	result := &SessionUsageResult{Report: report}
	if err != nil {
		text := err.Error()
		result = &SessionUsageResult{Error: &text}
	} else {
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
		dialog.form.SetSelected(UsageControlHours, cursor)
		profiles := map[string]struct{}{}
		for _, profile := range dialog.profiles {
			profiles[profile] = struct{}{}
		}
		for _, profile := range report.Profiles {
			profiles[profile] = struct{}{}
		}
		dialog.profiles = slices.Sorted(maps.Keys(profiles))
		if selected := dialog.query.HourStartsMs; selected != nil {
			before := len(*selected)
			*selected = slices.DeleteFunc(*selected, func(hour int64) bool { return !inGraph(hour) })
			if len(*selected) != before {
				d.usageRequestGeneration++
				dialog.generation = d.usageRequestGeneration
				dialog.report = nil
				return
			}
		}
	}
	dialog.report = result
}

func (d *DashboardState) handleSessionUsageReportEvent(event tea.Msg, dialog SessionUsageDialog) DashboardAction {
	var modifiers tea.KeyMod
	if mouse, ok := event.(tea.MouseMsg); ok {
		modifiers = mouse.Mouse().Mod
	}
	result := dialog.form.Handle(event)
	d.lastEventConsumed = result.Consumed
	action := dialog.combo.Route(result.Action)
	reload := false
	profileIndex := func() int {
		if dialog.query.Profile != nil {
			if index := slices.Index(dialog.profiles, *dialog.query.Profile); index >= 0 {
				return index + 1
			}
		}
		return 0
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
		case UsageControlProfile:
			dialog.combo.Open(UsageControlProfile, profileIndex())
		case UsageControlHours:
			hadSelection := dialog.query.HourStartsMs != nil
			hadLegacyHour := dialog.query.HourStartMs != nil
			dialog.query.HourStartsMs = nil
			dialog.query.HourStartMs = nil
			reload = hadSelection || hadLegacyHour
			dialog.hourAnchor = nil
			dialog.hourCursor = nil
			dialog.form.SetSelected(UsageControlHours, max(len(dialog.hours)-(dialog.hiddenHours+1), 0))
		case UsageControlRefresh:
			reload = true
		}
	case chat.InteractionComboBoxCommit[UsageControl]:
		if action.ID == UsageControlProfile {
			dialog.query.Profile = nil
			if index := action.Index - 1; action.Index > 0 && index < len(dialog.profiles) {
				profile := dialog.profiles[index]
				dialog.query.Profile = &profile
			}
			reload = true
		}
	case chat.InteractionSelect[UsageControl]:
		switch action.ID {
		case UsageControlHours:
			if position := dialog.hiddenHours + action.Index; position >= 0 && position < len(dialog.hours) {
				hour := dialog.hours[position].StartMs
				shift := modifiers.Contains(tea.ModShift)
				ctrl := modifiers.Contains(tea.ModCtrl)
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
				var selected core.UsageHours
				switch {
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
				dialog.query.HourStartsMs = &selected
				reload = true
			}
		case UsageControlRows:
			dialog.selectedKey = nil
			if action.Index >= 0 && action.Index < len(dialog.rowKeys) {
				key := dialog.rowKeys[action.Index]
				dialog.selectedKey = &key
			}
			dialog.selectedRow = action.Index
		}
	case chat.InteractionToggle[UsageControl]:
		if action.ID == UsageControlSuspended {
			dialog.query.IncludeSuspended = !dialog.query.IncludeSuspended
			reload = true
		}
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

// quotaForecastLines is the Quota Pace & Forecast section: every window
// burning faster than its sustainable pace, worst pace first.
func quotaForecastLines(report *core.SessionUsageReport, now int64) []string {
	var forecasts []*core.ProfileQuotaProjection
	for index := range report.QuotaProjections {
		if projection := &report.QuotaProjections[index]; projection.PaceRatio != nil && *projection.PaceRatio > 1.0 {
			forecasts = append(forecasts, projection)
		}
	}
	if len(forecasts) == 0 {
		return nil
	}
	orZero := func(value *float64) float64 {
		if value == nil {
			return 0
		}
		return *value
	}
	orMax := func(value *int64) int64 {
		if value == nil {
			return math.MaxInt64
		}
		return *value
	}
	slices.SortStableFunc(forecasts, func(left, right *core.ProfileQuotaProjection) int {
		return cmp.Or(
			totalCmp(orZero(right.PaceRatio), orZero(left.PaceRatio)),
			cmp.Compare(orMax(left.ProjectedExhaustionEpochSeconds), orMax(right.ProjectedExhaustionEpochSeconds)),
			strings.Compare(left.ProfileID, right.ProfileID),
			strings.Compare(left.WindowLabel, right.WindowLabel),
		)
	})
	duration := func(end *int64) string {
		if end == nil {
			return "unknown"
		}
		secs := core.SaturatingSubInt64(*end, now)
		hours := secs / 3600
		switch {
		case hours >= 24:
			return fmt.Sprintf("%dd %dh", hours/24, hours%24)
		case hours >= 1:
			return fmt.Sprintf("%dh", hours)
		}
		return fmt.Sprintf("%dm", max(secs/60, 1))
	}
	lines := make([]string, 0, len(forecasts)+1)
	lines = append(lines, "Quota Pace & Forecast")
	for _, projection := range forecasts {
		lines = append(lines, fmt.Sprintf("%s  %s  %d%% left  %.1f× pace  exhausts in %s (resets in %s)",
			projection.ProfileID,
			projection.WindowLabel,
			projection.RemainingPercent,
			*projection.PaceRatio,
			duration(projection.ProjectedExhaustionEpochSeconds),
			duration(projection.ResetsAtEpochSeconds)))
	}
	return lines
}

// assembleSummaryLines fits the provider totals and quota forecast into
// budget rows, keeping exhaustion warnings visible when provider totals fill
// a short terminal.
func assembleSummaryLines(providerLines, forecastLines []string, budget int) []string {
	if budget == 0 {
		return nil
	}
	if len(providerLines)+len(forecastLines) <= budget {
		return append(slices.Clone(providerLines), forecastLines...)
	}
	if len(forecastLines) == 0 {
		explanation := ""
		if len(providerLines) > 0 {
			explanation = providerLines[len(providerLines)-1]
		}
		visible := max(budget-2, 0)
		hidden := max(len(providerLines)-(1+visible), 0)
		lines := slices.Clone(providerLines[:min(visible, len(providerLines))])
		lines = append(lines, fmt.Sprintf("… %d more provider rows (enlarge terminal)", hidden))
		if budget > 1 {
			lines = append(lines, explanation)
		}
		return lines
	}
	// Reserve at most one summary line for clipped provider totals.
	minProvider := 0
	if len(providerLines) > 0 && budget >= 4 {
		minProvider = 1
	}
	forecastBudget := min(len(forecastLines), max(budget-minProvider, 0))
	providerBudget := max(budget-forecastBudget, 0)

	var providers []string
	switch {
	case providerBudget == 0:
	case len(providerLines) > providerBudget:
		if providerBudget == 1 {
			count := max(len(providerLines)-1, 1)
			providers = []string{fmt.Sprintf("… %d provider rows (enlarge terminal)", count)}
		} else {
			explanation := providerLines[len(providerLines)-1]
			visible := max(providerBudget-2, 0)
			hidden := max(len(providerLines)-(1+visible), 0)
			providers = slices.Clone(providerLines[:min(visible, len(providerLines))])
			providers = append(providers, fmt.Sprintf("… %d more provider rows (enlarge terminal)", hidden), explanation)
		}
	default:
		providers = slices.Clone(providerLines)
	}

	var forecasts []string
	switch {
	case forecastBudget == 0:
	case len(forecastLines) > forecastBudget:
		warnings := max(len(forecastLines)-1, 0)
		// forecastLines[0] is the section title; [1] is the worst pace.
		top := forecastLines[1]
		switch forecastBudget {
		case 1:
			if warnings > 1 {
				top = fmt.Sprintf("%s (+%d more)", top, warnings-1)
			}
			forecasts = []string{top}
		case 2:
			title := "Quota Pace & Forecast"
			if more := max(warnings-1, 0); more > 0 {
				title = fmt.Sprintf("Quota Pace & Forecast (+%d more)", more)
			}
			forecasts = []string{title, top}
		default:
			shownWarnings := forecastBudget - 2
			hidden := max(warnings-shownWarnings, 0)
			forecasts = slices.Clone(forecastLines[:1+shownWarnings])
			forecasts = append(forecasts, fmt.Sprintf("… %d more quota warnings (enlarge terminal)", hidden))
		}
	default:
		forecasts = slices.Clone(forecastLines)
	}
	return append(providers, forecasts...)
}

// providerTotals uses the same provider snapshot as quota pools; file-backed
// profiles can remain unresolved until background discovery finishes.
func providerTotals(dashboard *DashboardState, report *core.SessionUsageReport, width int) []string {
	type quotaShare struct {
		used  *uint64
		price *uint32
	}
	type providerTotal struct {
		cost         core.CostUsdTicks
		partial      bool
		quotaPartial bool
		quotas       []quotaShare
	}
	config := dashboard.config.Get()
	labelFor := func(id string) string {
		profile, ok := config.Profiles[id]
		if !ok {
			return id + " (unconfigured)"
		}
		return profileProvider(id, &profile, &dashboard.quotaProviders).DisplayName()
	}
	totals := map[string]*providerTotal{}
	entry := func(label string) *providerTotal {
		total, ok := totals[label]
		if !ok {
			total = &providerTotal{cost: core.KnownCost(0)}
			totals[label] = total
		}
		return total
	}
	for index := range report.ProfileUsage {
		usage := &report.ProfileUsage[index]
		label := "Unattributed profile"
		if usage.Profile != nil {
			label = labelFor(*usage.Profile)
		}
		total := entry(label)
		// Overflow is an unknown estimate, never a wrapped dollar total.
		cost, err := core.AddCost(total.cost, usage.CostUsdTicks)
		if err != nil {
			cost = core.CostUsdTicks{Unknown: true}
		}
		total.cost = cost
		total.partial = total.partial || usage.Coverage.IsPartial()
	}
	// The report owns account membership: idle and unreadable weekly
	// accounts are included; API accounts have no weekly capacity to pool.
	for _, quota := range report.QuotaUsage {
		total := entry(labelFor(quota.Profile))
		total.quotaPartial = total.quotaPartial || quota.Partial
		total.quotas = append(total.quotas, quotaShare{used: quota.ConsumedBasisPoints, price: quota.MonthlyPriceUsd})
	}
	labels := slices.Sorted(maps.Keys(totals))
	slices.SortStableFunc(labels, func(a, b string) int {
		if order := core.DescendingCost(totals[a].cost, totals[b].cost); order != 0 {
			return order
		}
		return strings.Compare(a, b)
	})
	lines := []string{}
	for _, label := range labels {
		total := totals[label]
		unweighted := false
		unread := len(total.quotas) == 0
		for _, share := range total.quotas {
			if share.price == nil || *share.price == 0 {
				unweighted = true
			}
			if share.used == nil {
				unread = true
			}
		}
		quota := "quota n/a"
		if !unread {
			// Match quota pools: if any plan weight is unknown, use equal
			// weights for every member rather than mixing incompatible
			// units.
			weighted, weights := 0.0, 0.0
			for _, share := range total.quotas {
				weight := 1.0
				if !unweighted {
					weight = float64(*share.price)
				}
				weighted += float64(*share.used) * weight
				weights += weight
			}
			partial := ""
			if total.quotaPartial {
				partial = " (partial)"
			}
			suffix := ""
			if unweighted {
				suffix = " unweighted"
			}
			quota = fmt.Sprintf("~%.1f%%%s%s", weighted/weights/100, partial, suffix)
		}
		amount := fmt.Sprintf("%s · %s", dollars(total.cost, total.partial), quota)
		labelWidth := max(width-(chat.RawLine(amount).Width()+1), 0)
		item := truncateToCells(label, labelWidth, TruncateSummary) + " " + amount
		if len(lines) > 0 && chat.RawLine(lines[len(lines)-1]).Width()+3+chat.RawLine(item).Width() <= width {
			lines[len(lines)-1] += " · " + item
		} else {
			lines = append(lines, item)
		}
	}
	if len(lines) > 0 {
		lines = append(lines, "Weekly quota consumed in window · all account use")
	}
	return lines
}

// sessionUsageReportRender is the module's render (named apart from
// render.go's).
func sessionUsageReportRender(frame *chat.Frame, area uv.Rectangle, dashboard *DashboardState, dialog *SessionUsageDialog, surfaces *chat.FrameSurfaces) {
	popup := centeredModal(frame, surfaces, 92, 32, area)
	inner := chat.RectInner(popup, chat.Margin{Horizontal: 1, Vertical: 1})
	form := &dialog.form
	form.BeginFrame()
	title := dismissibleModalTitle(&form.Form, popup, "Usage by session", chat.Title(true), true)
	frame.RenderWidget(chat.Modal().WithTitle(title), popup)
	if inner.Dy() < 9 {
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
	selectedProfile := 0
	if dialog.query.Profile != nil {
		if index := slices.Index(dialog.profiles, *dialog.query.Profile); index >= 0 {
			selectedProfile = index + 1
		}
	}
	form.Declare(UsageControlProfile, chat.ControlKindComboBox{
		Len:      len(dialog.profiles) + 1,
		Selected: dialog.combo.Selection(UsageControlProfile, selectedProfile),
		Expanded: dialog.combo.IsOpen(UsageControlProfile),
	})
	frame.RenderWidget(chat.NewParagraph(chat.RawText("Profile")), uv.Rect(inner.Min.X, inner.Min.Y, min(8, inner.Dx()), 1))
	chat.CheckboxRender(
		frame,
		uv.Rect(inner.Min.X, inner.Min.Y+ifCompact(1, 2), inner.Dx(), 1),
		"Include suspended sessions",
		dialog.query.IncludeSuspended,
		true,
		&form.Form,
		UsageControlSuspended,
	)
	window := "last 24 clock hours"
	switch hours := dialog.query.HourStartsMs; {
	case hours == nil:
	case len(*hours) == 0:
		window = "no hours selected"
	case len(*hours) > 1:
		window = fmt.Sprintf("%d hours selected", len(*hours))
	default:
		ms := (*hours)[0]
		zone := func(ms int64) time.Time { return time.UnixMilli(ms).In(displayZone()) }
		window = fmt.Sprintf("%s–%s", zone(ms).Format("Mon Jan 2 15:04"), zone(ms+core.HourMs).Format("15:04"))
	}
	// A short terminal keeps the rows and drops the graph.
	barRows := 2
	switch {
	case inner.Dy() >= 24:
		barRows = 5
	case compact:
		barRows = 1
	}
	headerHeight := ifCompact(3, 5)
	// The chart label row occupies one of these rows; normal mode adds a
	// gap.
	rowGap := ifCompact(1, 2)
	hints := []string{
		"Click/←→ hour · Ctrl toggle · Shift range · Ctrl+Shift add · Enter all",
		"Sub-agents included · profile filters turns · + partial · ░ unpriced · base rates",
	}
	shownHints := hints[ifCompact(1, 0):]
	footerHeight := len(shownHints) + 1
	var providerLines, forecastLines []string
	if dialog.report != nil && dialog.report.Error == nil {
		providerLines = providerTotals(dashboard, &dialog.report.Report, inner.Dx())
		forecastLines = quotaForecastLines(&dialog.report.Report, int64(core.EpochSeconds()))
	}
	// Keep the chart and at least one selectable detail row on short
	// screens.
	summaryBudget := max(inner.Dy()-(headerHeight+barRows+rowGap+footerHeight+1), 0)
	summaryLines := assembleSummaryLines(providerLines, forecastLines, summaryBudget)
	providerHeight := len(summaryLines)
	chartY := inner.Min.Y + headerHeight + providerHeight
	frame.RenderWidget(
		chat.NewParagraph(chat.RawText(strings.Join(summaryLines, "\n"))),
		uv.Rect(inner.Min.X, chartY-providerHeight, inner.Dx(), providerHeight),
	)
	renderHourChart(frame, uv.Rect(inner.Min.X, chartY, inner.Dx(), barRows+1), dialog, barRows, form)
	rowsY := chartY + barRows + rowGap
	rowsArea := uv.Rect(inner.Min.X, rowsY, inner.Dx(), max(inner.Max.Y-(rowsY+footerHeight), 0))
	switch {
	case dialog.report == nil:
		frame.RenderWidget(chat.NewParagraph(chat.RawText("Loading usage…")).WithStyle(chat.Muted()), rowsArea)
	case dialog.report.Error != nil:
		frame.RenderWidget(
			chat.NewParagraph(chat.RawText(fmt.Sprintf("Usage load failed: %s\nUse Refresh to retry.", *dialog.report.Error))).
				WithWrap(chat.Wrap{Trim: false}).
				WithStyle(chat.Muted()),
			rowsArea,
		)
	default:
		report := &dialog.report.Report
		partial := false
		for index := range report.Sessions {
			if report.Sessions[index].IsPartial() {
				partial = true
				break
			}
		}
		frame.RenderWidget(
			chat.NewParagraph(chat.RawText(fmt.Sprintf("Total %s · %s · estimated API USD", dollars(report.CostUsdTicks, partial), window))),
			uv.Rect(inner.Min.X, inner.Min.Y+headerHeight-1, inner.Dx(), 1),
		)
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
		modelName := func(model *string) string {
			if model == nil {
				return "Unknown model"
			}
			return *model
		}
		usageModel := func(model *string) (string, bool) {
			if model == nil {
				return "", false
			}
			return *model, true
		}
		if len(report.Sessions) > 0 {
			for _, agents := range report.AgentUsage {
				rolePartial := partial
				for _, model := range agents.Models {
					if model.UnreportedTurns > 0 {
						rolePartial = true
						break
					}
				}
				pushRow(
					chat.StyledLine(fmt.Sprintf("%s  %s", agents.Role.Label(), dollars(agents.CostUsdTicks, rolePartial)), chat.Title(false)),
					&UsageRow{kind: usageRowRole, role: agents.Role},
				)
				for _, model := range agents.Models {
					cost := dollars(model.CostUsdTicks, partial || model.UnreportedTurns > 0)
					detail := cost
					if model.UnreportedTurns > 0 {
						detail = fmt.Sprintf("%s · %d %s unreported", cost, model.UnreportedTurns, usageTurnNoun(model.UnreportedTurns))
					}
					name := truncateToCells(modelName(model.Model), max(inner.Dx()-(chat.RawLine(detail).Width()+4), 0), TruncatePlain)
					modelID, hasModel := usageModel(model.Model)
					pushRow(
						chat.RawLine(fmt.Sprintf("  %s  %s", name, detail)),
						&UsageRow{kind: usageRowModelTotal, role: agents.Role, model: modelID, hasModel: hasModel},
					)
				}
				pushRow(chat.Line{}, nil)
			}
		}
		for index := range report.Sessions {
			session := &report.Sessions[index]
			cost := dollars(session.CostUsdTicks, session.IsPartial())
			if session.Suspended {
				cost += " · suspended"
			}
			name := fmt.Sprintf("%s  [%s]", session.Title, session.Profile)
			name = truncateToCells(name, max(inner.Dx()-(len(cost)+2), 0), TruncateSummary)
			pushRow(
				chat.LineFrom(chat.StyledSpan(name, chat.Title(false)), chat.RawSpan("  "+cost)),
				&UsageRow{kind: usageRowSession, sessionID: session.SessionID},
			)
			for _, model := range session.Models {
				unreported := model.UnreportedTurns
				total, hasTotal := model.Totals["total_tokens"]
				var tokens string
				switch {
				case hasTotal && unreported == 0:
					tokens = fmt.Sprintf("%d tokens", total.Tokens)
				case hasTotal:
					tokens = fmt.Sprintf("%d tokens · %d %s unreported", total.Tokens, unreported, usageTurnNoun(unreported))
				case unreported == 0:
					tokens = "tokens unknown"
				default:
					tokens = fmt.Sprintf("%d %s unreported", unreported, usageTurnNoun(unreported))
				}
				detail := fmt.Sprintf("%s  %s", dollars(model.CostUsdTicks, unreported > 0), tokens)
				name := truncateToCells(modelName(model.Model), max(inner.Dx()-(chat.RawLine(detail).Width()+6), 0), TruncatePlain)
				modelID, hasModel := usageModel(model.Model)
				pushRow(
					chat.RawLine(fmt.Sprintf("    %s  %s", name, detail)),
					&UsageRow{kind: usageRowModel, sessionID: session.SessionID, model: modelID, hasModel: hasModel},
				)
			}
			coverage := &session.Coverage
			unfinished := ""
			if coverage.UnfinishedTurns > 0 {
				unfinished = fmt.Sprintf(" · %d unfinished", coverage.UnfinishedTurns)
			}
			pushRow(
				chat.StyledLine(fmt.Sprintf(
					"    %d sub-agents · %d/%d turns reported%s",
					session.SubagentCount,
					coverage.FullTurnReports,
					coverage.RecordedTurns,
					unfinished,
				), chat.Muted()),
				&UsageRow{kind: usageRowCoverage, sessionID: session.SessionID},
			)
			pushRow(chat.Line{}, nil)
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
		chat.ChoiceListRenderWithRows(frame, rowsArea, lines, selected, rowMap, nil, &form.Form, UsageControlRows)
		if len(lines) == 0 {
			frame.RenderWidget(
				chat.NewParagraph(chat.RawText("No sessions match these filters.")).WithStyle(chat.Muted()),
				rowsArea,
			)
		}
	}
	for row := range shownHints {
		hint := shownHints[len(shownHints)-1-row]
		frame.RenderWidget(
			chat.NewParagraph(chat.RawText(hint)).WithStyle(chat.Muted()),
			uv.Rect(inner.Min.X, inner.Max.Y-2-row, inner.Dx(), 1),
		)
	}
	form.RenderActions(
		frame,
		uv.Rect(inner.Min.X, inner.Max.Y-1, inner.Dx(), 1),
		[]chat.ButtonSpec[UsageControl]{
			{ID: UsageControlRefresh, Label: "Refresh", Enabled: true},
			{ID: UsageControlClose, Label: "Close", Enabled: true},
		},
	)
	// Dropdown popups draw last so they own the cells and pointer surface
	// beneath them.
	profileOptions := []chat.Line{chat.RawLine("All")}
	for _, profile := range dialog.profiles {
		profileOptions = append(profileOptions, chat.RawLine(profile))
	}
	value := "All"
	if dialog.query.Profile != nil {
		value = *dialog.query.Profile
	}
	chat.ComboBoxRender(
		frame,
		area,
		uv.Rect(inner.Min.X+8, inner.Min.Y, min(max(inner.Dx()-8, 0), 40), 1),
		value,
		profileOptions,
		dialog.combo.Selection(UsageControlProfile, selectedProfile),
		dialog.combo.IsOpen(UsageControlProfile),
		true,
		"Profile",
		chat.PopupSideBelow,
		chat.ComboBoxDefaultMaxVisibleRows,
		&form.Form,
		UsageControlProfile,
	)
	form.EndFrame(UsageControlClose)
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
		if top := step * magnitude; top >= dollars*0.999_999 {
			return top
		}
	}
	return 10.0 * magnitude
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
	dialog.hiddenHours = hidden
	hours := dialog.hours[hidden:]
	selected := func(hour core.HourlyUsage) bool {
		return dialog.query.HourStartsMs != nil && slices.Contains(*dialog.query.HourStartsMs, hour.StartMs)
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
		full := float64(barRows) * 8.0
		scaled := float64(hour.KnownCostUsdTicks) / 10_000_000_000.0 / top * full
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
	form.RegisterColumns(
		UsageControlHours,
		uv.Rect(area.Min.X+gutter, area.Min.Y, shown*pitch, area.Dy()),
		cursor,
		columns,
		shown > 0,
	)
}

// usageTurnNoun is "turn" for one unreported turn and "turns" otherwise.
func usageTurnNoun(count uint64) string {
	if count == 1 {
		return "turn"
	}
	return "turns"
}
