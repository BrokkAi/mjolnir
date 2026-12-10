// Port of mj-tui/src/render/quotas.rs.
package tui

import (
	"fmt"
	"iter"
	"maps"
	"math"
	"math/bits"
	"slices"
	"strconv"
	"strings"
	"time"

	uv "github.com/charmbracelet/ultraviolet"

	"github.com/BrokkAi/mjolnir/go/internal/chat"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"github.com/BrokkAi/mjolnir/go/internal/wiretypes"
)

// SummaryReading is one reading in a minimized pane: a name, its value, and
// how healthy the value is. A reading with no health to report draws in the
// ordinary foreground rather than claiming a colour it has not earned.
type SummaryReading struct {
	name  string
	value string
	// color is the reading's health colour; the zero Color is Rust's None.
	color chat.Color
}

// minimizedTargetsLine is one row summarising every target host and its CPU
// load, for the minimized Targets pane.
//
// A reading that cannot be trusted says so rather than showing a number: an
// unavailable probe, a sample that stopped refreshing, and a fleet reading
// that carries no CPU figure are all named explicitly.
func minimizedTargetsLine(dashboard *DashboardState, width int, pressed bool) chat.Line {
	nowEpochSeconds := uint64(max(time.Now().Unix(), 0))
	var readings []SummaryReading
	for _, detail := range capacityDetailsInKeyOrder(dashboard) {
		// Same rule as the expanded table: a host whose listed targets are
		// all unavailable shows no reading.
		if allListedTargetsUnavailable(detail.Reading.TargetIDs, dashboard) {
			readings = append(readings, SummaryReading{name: detail.Reading.Host, value: l10n.T("unavailable")})
			continue
		}
		if detail.Refreshing {
			readings = append(readings, SummaryReading{name: detail.Reading.Host, value: l10n.T("refreshing") + chat.ThemeGlyphs().Ellipsis})
			continue
		}
		reading := &detail.Reading
		value := l10n.T("unavailable")
		var cpuPercent *uint8
		switch {
		case reading.Kind == core.DeploymentCapacityKindHost && reading.HasReading:
			if reading.CPUPercent != nil {
				value = fmt.Sprintf("%d%%", *reading.CPUPercent)
				cpuPercent = reading.CPUPercent
			} else {
				value = l10n.T("no CPU")
			}
		case reading.Kind == core.DeploymentCapacityKindAwsFleet && reading.FleetInstances != nil:
			value = reading.FleetMachinesLabel()
		}
		_, stale := reading.Staleness(nowEpochSeconds)
		summary := SummaryReading{name: detail.Reading.Host, value: value}
		if stale {
			summary.value = l10n.F("%s (stale)", value)
		}
		// A busy host has little headroom, so the scale runs the other way
		// round from a quota's.
		if cpuPercent != nil && !stale {
			summary.color = headroomColor(100 - min(*cpuPercent, 100))
		}
		readings = append(readings, summary)
	}
	return summaryRow(l10n.T("Targets"), l10n.Tc("targets", "none configured"), readings, width, pressed)
}

// minimizedQuotaLine is a weighted reading for each independently metered
// provider pool.
func minimizedQuotaLine(dashboard *DashboardState, width int, pressed bool, now uint64) chat.Line {
	var readings, statuses []SummaryReading
	for _, provider := range providerPools(dashboard.config.Get(), dashboard.quotas, &dashboard.quotaProviders, now) {
		for p := range provider.Pools {
			pool := &provider.Pools[p]
			name := provider.Provider.DisplayName()
			if pool.Label != "" {
				name = provider.Provider.DisplayName() + " " + pool.Label
			}
			value := pool.percentage()
			if slices.ContainsFunc(pool.Members, func(member PoolMember) bool {
				_, refreshing := dashboard.quotaRefreshing[member.ID]
				return refreshing
			}) {
				value = l10n.F("%s (refreshing)", value)
			}
			readings = append(readings, SummaryReading{name: name, value: value, color: providerAccent(provider.Provider)})
		}
		for _, text := range provider.Text {
			status := text.Text
			if _, refreshing := dashboard.quotaRefreshing[text.ID]; refreshing {
				status = l10n.T("refreshing") + chat.ThemeGlyphs().Ellipsis
			} else if text.CheckRefused {
				status = l10n.T("check refused")
			}
			statuses = append(statuses, SummaryReading{name: text.ID, value: status})
		}
	}
	readings = append(readings, statuses...)
	return summaryRow(l10n.T("Profiles"), l10n.Tc("profiles", "none configured"), readings, width, pressed)
}

// summaryRow is a minimized pane's single row, drawn as the pane's own title
// so it keeps the rule the full pane has. Readings are comma-separated and
// truncated rather than wrapped, because the row is one row. none is what
// the row says when it has no readings.
func summaryRow(label, none string, readings []SummaryReading, width int, pressed bool) chat.Line {
	// A minimized pane is still a pane, so its one row opens the way a
	// bordered one does and the rule carries on between the label and the
	// readings: `─ Profiles ▾ ── claude-1 63% ────`.
	opening, divider := "─", "── "
	title := paneTitleLabel(label, true)
	used := cellWidth(opening) + cellWidth(title) + cellWidth(divider)
	titleSpan := chat.RawSpan(title)
	if pressed {
		titleSpan = chat.StyledSpan(title, chat.Selection(true))
	}
	spans := []chat.Span{chat.RawSpan(opening), titleSpan, chat.RawSpan(divider)}
	// Leave room for the rule the title runs into, so the readings never
	// push it off the row and it never butts straight against a value.
	budget := max(width-4, 0)
	if len(readings) == 0 {
		spans = append(spans, chat.RawSpan(none+" "))
		return chat.LineFrom(spans...)
	}
	for index, reading := range readings {
		separator := ", "
		if index == 0 {
			separator = ""
		}
		text := separator + reading.name + " " + reading.value
		textWidth := cellWidth(text)
		if used+textWidth > budget {
			ellipsis := chat.ThemeGlyphs().Ellipsis
			if index == 0 {
				spans = append(spans, chat.RawSpan(ellipsis+" "))
			} else {
				spans = append(spans, chat.RawSpan(", "+ellipsis+" "))
			}
			return chat.LineFrom(spans...)
		}
		used += textWidth
		if separator != "" {
			spans = append(spans, chat.RawSpan(separator))
		}
		spans = append(spans, chat.RawSpan(reading.name+" "))
		if reading.color.IsSet() {
			spans = append(spans, chat.StyledSpan(reading.value, chat.Style{}.Foreground(reading.color)))
		} else {
			spans = append(spans, chat.RawSpan(reading.value))
		}
	}
	// The rule picks up where the title stops, so the title closes with a
	// space the way a bordered pane's does.
	spans = append(spans, chat.RawSpan(" "))
	return chat.LineFrom(spans...)
}

// quotaRemainingPercent is the share of a window left, from its reported
// percentage or else from its used and limit counts; false when neither is
// readable.
func quotaRemainingPercent(window *wiretypes.QuotaWindow) (uint8, bool) {
	if window.RemainingPercent != nil {
		return min(*window.RemainingPercent, 100), true
	}
	if window.Used == nil || window.Limit == nil {
		return 0, false
	}
	used, limit := *window.Used, *window.Limit
	if limit <= 0 {
		return 0, false
	}
	// limit.saturating_sub(used).clamp(0, limit), times 100 over limit in
	// 128 bits as Rust's i128 does.
	remaining := limit - used
	switch {
	case used < 0 && remaining < limit:
		// limit - used overflowed past i64::MAX; it saturates there.
		remaining = limit
	case remaining < 0:
		remaining = 0
	case remaining > limit:
		remaining = limit
	}
	hi, lo := bits.Mul64(uint64(remaining), 100)
	quotient, _ := bits.Div64(hi, lo, uint64(limit))
	return uint8(quotient), true
}

// weeklyQuotaExhausted reports whether the profile's weekly window has less
// than one percent left.
func weeklyQuotaExhausted(quota *wiretypes.ProfileQuota) bool {
	window := quota.WeeklyWindow()
	if window == nil {
		return false
	}
	remaining, ok := quotaRemainingPercent(window)
	return ok && remaining < 1
}

// quotaColumnWidth is the width of a column: its widest cell or its
// header, at most maximum.
func quotaColumnWidth(header string, contentWidths iter.Seq[int], maximum int) int {
	width := chat.RawLine(header).Width()
	for content := range contentWidths {
		width = max(width, content)
	}
	return min(width, math.MaxUint16, maximum)
}

// quotaPaneWidth is enough space for seven readable profile segments,
// without forcing short dashboards to reserve the width of expanded notes.
func quotaPaneWidth(dashboard *DashboardState) int {
	return 76
}

// quotaContentHeight is the lines the Quota pane wants at its own width.
func quotaContentHeight(dashboard *DashboardState) int {
	now := uint64(max(time.Now().Unix(), 0))
	lines := quotaLines(dashboard, max(quotaPaneWidth(dashboard)-2, 0), now, false)
	return max(len(lines.lines), 1)
}

// renderQuotas draws the Quota pane at the current time.
func renderQuotas(frame *chat.Frame, area uv.Rectangle, dashboard *DashboardState, size *core.PaneSize) {
	now := uint64(max(time.Now().Unix(), 0))
	renderQuotasAt(frame, area, dashboard, size, now)
}

// quotaRefreshStatus is the title's refresh status. The age is the oldest
// reading among profiles the daemon is free to check; a profile whose check
// was refused is waiting for its next check, which a refresh does not bring
// forward, so it is named as pending instead of holding the age back.
func quotaRefreshStatus(quotas map[string]wiretypes.ProfileQuota, now uint64) string {
	pending := func(quota *wiretypes.ProfileQuota) bool {
		next, ok := quota.NextCheckAt()
		return ok && next > now
	}
	var age, oldestOverall *uint64
	var waiting []string
	for _, id := range slices.Sorted(maps.Keys(quotas)) {
		quota := quotas[id]
		refreshed := quota.RefreshedAtEpochSeconds
		if oldestOverall == nil || refreshed < *oldestOverall {
			oldestOverall = &refreshed
		}
		if pending(&quota) {
			waiting = append(waiting, id)
			continue
		}
		if age == nil || refreshed < *age {
			age = &refreshed
		}
	}
	if age == nil {
		// Every profile is waiting: show how old the oldest reading is.
		age = oldestOverall
	}
	refreshed := l10n.T("not refreshed")
	if age != nil {
		refreshed = l10n.F("refreshed %s", refreshAge(now, *age))
	}
	if len(waiting) == 0 {
		return refreshed
	}
	return l10n.F("%s, pending: %s", refreshed, strings.Join(waiting, ", "))
}

// renderQuotasAt draws the Quota pane at now. size is set on the combined surface, where the pane carries its
// size controls and its title opens the pane's menu.
func renderQuotasAt(frame *chat.Frame, area uv.Rectangle, dashboard *DashboardState, size *core.PaneSize, now uint64) {
	// Provider discovery is polled once per frame by the combined renderer,
	// before pane sizing, so sizing and drawing use the same snapshot.
	var refreshStatus string
	if len(dashboard.quotaRefreshing) > 0 {
		refreshStatus = l10n.T("refreshing") + chat.ThemeGlyphs().Ellipsis
	} else {
		refreshStatus = quotaRefreshStatus(dashboard.quotas, now)
	}
	// On the combined surface (size is set) the title opens the pane's
	// menu, and says so with a dropdown mark.
	label := paneTitleLabel(l10n.T("Profiles"), size != nil)
	labelWidth := chat.RawLine(label).Width()
	titleBudget := max(area.Dx()-2, 0)
	if size != nil {
		titleBudget = paneTitleContentWidth(area.Dx(), dashboard.paneMaximizeEnabled(SupportPaneQuota))
	}
	statusBudget := max(titleBudget-labelWidth, 0)
	status := truncateToCells("("+refreshStatus+") ", statusBudget, TruncateSummary)
	pressed := size != nil && registerPaneTitleMenu(dashboard, SupportPaneQuota, uv.Rect(
		area.Min.X+1,
		area.Min.Y,
		min(labelWidth, math.MaxUint16, titleBudget),
		min(area.Dy(), 1)))
	labelSpan := chat.RawSpan(label)
	if pressed {
		labelSpan = chat.StyledSpan(label, chat.Selection(true))
	}
	title := chat.LineFrom(labelSpan, chat.StyledSpan(status, chat.Style{}.Foreground(chat.ThemePalette().Muted)))

	focused := dashboard.focus == FocusQuota
	block := chat.Panel(focused).WithTitle(title)
	if size != nil {
		block = block.WithTitle(paneSizeControls(*size, dashboard.paneMaximizeEnabled(SupportPaneQuota)))
	}
	inner := block.Inner(area)
	frame.RenderWidget(block, area)
	laid := quotaLines(dashboard, inner.Dx(), now, focused)
	viewport := inner.Dy()
	dashboard.quotaViewport = viewport
	offset := min(dashboard.quotaScroll, max(len(laid.lines)-viewport, 0))
	selected := dashboard.selectedQuotaRow()
	var renderedSelection *quotaRenderedSelection
	if selected != nil {
		for _, poolRow := range laid.poolRows {
			if poolRow.Row != selected {
				continue
			}
			if renderedSelection == nil {
				renderedSelection = &quotaRenderedSelection{row: selected, first: poolRow.Line, last: poolRow.Line}
			} else {
				renderedSelection.last = poolRow.Line
			}
		}
	}
	previous := dashboard.quotaRenderedSelection
	moved := (previous == nil) != (renderedSelection == nil) ||
		(previous != nil && *previous != *renderedSelection)
	dashboard.quotaRenderedSelection = renderedSelection
	recenter := takeSelectionRecenter(dashboard, FocusQuota)
	if (recenter || (focused && moved)) && renderedSelection != nil {
		first, last := renderedSelection.first, renderedSelection.last
		if first < offset {
			offset = first
		}
		if last >= offset+viewport {
			offset = min(max(last+1-viewport, 0), first)
		}
	}
	frame.RenderWidget(chat.NewParagraph(chat.TextFrom(laid.lines...)).WithScroll(min(offset, math.MaxUint16), 0), inner)
	dashboard.quotaScroll = offset
	var poolAreas []wiretypes.DaemonPair[QuotaRow, uv.Rectangle]
	for _, poolRow := range laid.poolRows {
		if poolRow.Line >= offset && poolRow.Line < offset+viewport {
			poolAreas = append(poolAreas, wiretypes.DaemonPair[QuotaRow, uv.Rectangle]{
				First:  poolRow.Row,
				Second: uv.Rect(inner.Min.X, inner.Min.Y+(poolRow.Line-offset), inner.Dx(), 1),
			})
		}
	}
	dashboard.quotaPoolAreas = poolAreas
	var rowAreas []wiretypes.DaemonPair[string, uv.Rectangle]
	for _, profileRow := range laid.profileRows {
		if profileRow.Line >= offset && profileRow.Line < offset+viewport {
			rowAreas = append(rowAreas, wiretypes.DaemonPair[string, uv.Rectangle]{
				First:  profileRow.ID,
				Second: uv.Rect(inner.Min.X, inner.Min.Y+(profileRow.Line-offset), inner.Dx(), 1),
			})
		}
	}
	dashboard.quotaRowAreas = rowAreas
	renderSessionScrollbar(frame, area, len(laid.lines), offset, viewport)
}

// providerAccent is the colour a provider's pools draw in. Provider colours
// paint both foreground and background against the active theme;
// monochrome uses the theme palette.
func providerAccent(provider core.QuotaProvider) chat.Color {
	if chat.Current() == core.UiThemeMono {
		return chat.ThemePalette().Text
	}
	switch provider.(type) {
	case core.QuotaProviderAnthropic:
		return chat.ColorRGB(217, 119, 87)
	case core.QuotaProviderOpenAI:
		return chat.ColorRGB(16, 163, 127)
	case core.QuotaProviderGoogle:
		return chat.ColorRGB(66, 133, 244)
	case core.QuotaProviderXAI:
		return chat.ColorRGB(200, 200, 210)
	case core.QuotaProviderMoonshot:
		return chat.ColorRGB(150, 110, 230)
	case core.QuotaProviderDeepSeek:
		return chat.ColorRGB(77, 107, 254)
	case core.QuotaProviderZai:
		return chat.ColorRGB(60, 170, 200)
	case core.QuotaProviderMeta:
		return chat.ColorRGB(0, 129, 251)
	default:
		return chat.ThemePalette().Muted
	}
}

// tint blends accent towards the active theme's background, never an
// unknown terminal background; strength 1 keeps the accent. A colour that is
// not RGB cannot be blended and comes back unchanged.
func tint(accent chat.Color, strength float64) chat.Color {
	r, g, b, ok := accent.RGB()
	if !ok {
		return accent
	}
	br, bg, bb, ok := chat.ThemePalette().Background.RGB()
	if !ok {
		br, bg, bb = 30, 30, 30
	}
	mix := func(a, b uint8) uint8 {
		return uint8(math.Round(float64(b) + float64((float64(a)-float64(b))*strength)))
	}
	return chat.ColorRGB(mix(r, br), mix(g, bg), mix(b, bb))
}

// readableOn is a label colour with legible contrast on a provider fill:
// dark text on light backgrounds, light text on dark ones. Non-RGB fills and
// monochrome keep the theme text. Contrast is computed from the fill's own
// RGB value, not from a theme colour.
func readableOn(background chat.Color) chat.Color {
	r, g, b, ok := background.RGB()
	if !ok {
		return chat.ThemePalette().Text
	}
	// ASCII still paints RGB provider fills, so it needs the same contrast.
	if chat.Current() == core.UiThemeMono {
		return chat.ThemePalette().Text
	}
	linear := func(c uint8) float64 {
		value := float64(c) / 255.0
		if value <= 0.04045 {
			return value / 12.92
		}
		return math.Pow((value+0.055)/1.055, 2.4)
	}
	luminance := float64(0.2126*linear(r)) + float64(0.7152*linear(g)) + float64(0.0722*linear(b))
	// Black text beats white above this luminance (equal contrast ratios).
	if luminance > 0.179 {
		return chat.ColorRGB(16, 16, 16)
	}
	return chat.ColorRGB(245, 245, 245)
}

// resetLabel is the countdown to a reset, falling back to the provider's
// reset text when the report carries no timestamp.
func resetLabel(reset *int64, text *string, now uint64) string {
	if reset == nil && text != nil {
		return *text
	}
	return resetDuration(reset, now)
}

// resetDuration is the time from now until reset, as `2d3h`, `4h05m`, `4h`
// or `12m`; `?` when the reset is unknown.
func resetDuration(reset *int64, now uint64) string {
	if reset == nil {
		return "?"
	}
	seconds := uint64(max(*reset, 0))
	seconds = max(seconds, now) - now
	days := seconds / 86400
	hours := seconds % 86400 / 3600
	minutes := seconds % 3600 / 60
	switch {
	case days > 0:
		return l10n.F("%dd%dh", days, hours)
	case hours > 0 && minutes > 0:
		return l10n.F("%dh%02dm", hours, minutes)
	case hours > 0:
		return l10n.F("%dh", hours)
	default:
		return l10n.F("%dm", minutes)
	}
}

// poolBar is a pool's bar at width cells: the available share, then one
// refill segment per member that is not full.
func poolBar(pool *QuotaPool, width int, now uint64, accent chat.Color, refreshing map[string]struct{}) []chat.Span {
	isRefreshing := func(id string) bool {
		_, ok := refreshing[id]
		return ok
	}
	bankedMark := func(ascii bool) string {
		if ascii {
			return "B"
		}
		return "⟲"
	}
	percentage := pool.percentage()
	padding := 4
	if pool.Missing > 0 {
		padding++
	}
	suffixText := fmt.Sprintf(" %*s", padding, percentage)
	suffixWidth := len(suffixText)
	suffix := func() chat.Span {
		return chat.StyledSpan(suffixText, chat.Style{}.Foreground(accent).Bold())
	}
	weight := pool.reportedWeight()
	if weight == 0 {
		return []chat.Span{chat.RawSpan(strings.Repeat(" ", max(width-suffixWidth, 0))), suffix()}
	}
	type refill struct {
		member   *PoolMember
		capacity float64
	}
	var refills []refill
	for _, member := range pool.reportedMembers() {
		if member.Remaining < 100 || isRefreshing(member.ID) {
			refills = append(refills, refill{member, float64(member.Weight * float64(100-int(member.Remaining)))})
		}
	}
	available := pool.availableCapacity()
	apportion := func(width int) []int {
		capacities := make([]float64, len(refills))
		for i, refill := range refills {
			capacities[i] = refill.capacity
		}
		return refillWidths(available, capacities, float64(weight*100), width)
	}
	labelWidth := func(label string) int { return chat.RawSpan(label).Width() }
	percentageWidth := labelWidth(percentage)
	widths := apportion(width)
	hasRefill := slices.ContainsFunc(widths[1:], func(cells int) bool { return cells > 0 })
	reserved := 0
	if hasRefill {
		reserved = 1
	}
	inline := percentageWidth <= max(widths[0]-reserved, 0)
	if !inline {
		widths = apportion(max(width-suffixWidth, 0))
	}
	lastSegment := 0
	for index := len(widths) - 1; index >= 0; index-- {
		if widths[index] > 0 {
			lastSegment = index
			break
		}
	}
	ascii := chat.ASCII()
	pane := chat.ThemePalette().Surface
	_, _, _, accentRGB := accent.RGB()
	mono := chat.Current() == core.UiThemeMono
	useGlyphs := ascii || mono || !accentRGB
	refillColor := tint(accent, 0.24)
	// Text or a glyph on a segment colour. readableOn can only contrast with
	// an RGB colour; for a theme colour (and in monochrome) it returns the
	// theme text colour, which may be the segment colour itself, so draw in
	// the segment colour on the pane instead.
	on := func(colour chat.Color) chat.Style {
		if _, _, _, rgb := colour.RGB(); rgb && !mono {
			return chat.Style{}.Foreground(readableOn(colour)).Background(colour)
		}
		return chat.Style{}.Foreground(colour).Background(pane)
	}
	divider := func(colour chat.Color) chat.Span {
		if ascii {
			return chat.StyledSpan("|", on(colour))
		}
		// The segment keeps this cell; its right eighth exposes the pane.
		return chat.StyledSpan("▉", chat.Style{}.Foreground(colour).Background(pane))
	}
	fillGlyph := " "
	switch {
	case ascii:
		fillGlyph = "#"
	case useGlyphs:
		fillGlyph = "█"
	}
	// A full block draws in the foreground colour, so in Unicode glyph mode
	// the fill is the block itself; reversing it would paint the background
	// over the whole cell. ASCII `#` keeps reverse video to stay solid.
	// ASCII fills in reverse video so a percentage printed over the whole
	// fill keeps the fill's look; `on` keeps its two colours distinct.
	var fillStyle chat.Style
	switch {
	case ascii:
		fillStyle = on(accent).Add(chat.ModifierReversed)
	case useGlyphs:
		fillStyle = chat.Style{}.Foreground(accent).Background(pane)
	default:
		fillStyle = chat.Style{}.Foreground(readableOn(accent)).Background(accent)
	}
	var spans []chat.Span
	if widths[0] > 0 {
		split := lastSegment > 0
		cells := widths[0]
		if split {
			cells--
		}
		if inline {
			var labelStyle chat.Style
			switch {
			case useGlyphs && !ascii:
				labelStyle = chat.Style{}.Foreground(readableOn(pane)).Background(pane).Add(chat.ModifierReversed)
			case ascii:
				labelStyle = fillStyle
			default:
				labelStyle = on(accent)
			}
			spans = append(spans, chat.StyledSpan(percentage, labelStyle))
			cells -= percentageWidth
		}
		if cells > 0 {
			spans = append(spans, chat.StyledSpan(strings.Repeat(fillGlyph, cells), fillStyle))
		}
		if split {
			spans = append(spans, divider(accent))
		}
	}
	for index, refill := range refills {
		member := refill.member
		cells := widths[index+1]
		memberRefreshing := isRefreshing(member.ID)
		status := resetLabel(member.Reset, member.ResetText, now)
		if memberRefreshing {
			status = l10n.T("refreshing") + chat.ThemeGlyphs().Ellipsis
		}
		var banked *string
		if member.Banked != nil && *member.Banked > 0 {
			text := fmt.Sprintf("%s%d", bankedMark(ascii), *member.Banked)
			banked = &text
		}
		split := index+1 < lastSegment
		// Keep a divider cell at a boundary, and a refill glyph at the end
		// of a glyph bar when text would otherwise cover the segment.
		labelBudget := cells
		if split || useGlyphs {
			labelBudget = max(cells-1, 0)
		}
		candidates := []string{status}
		if memberRefreshing {
			// Shorter forms of "refreshing…", for a narrow segment.
			candidates = append(candidates, l10n.Tc("short refreshing status", "refresh"), l10n.Tc("short refreshing status", "check"))
		}
		shortStatus, hasShort := "", false
		for _, candidate := range candidates {
			if labelWidth(candidate) <= labelBudget {
				shortStatus, hasShort = candidate, true
				break
			}
		}
		label := ""
		if hasShort {
			label = shortStatus
			if banked != nil {
				if fullLabel := shortStatus + " " + *banked; labelWidth(fullLabel) <= labelBudget {
					label = fullLabel
				}
			}
		}
		if cells == 0 {
			continue
		}
		body := cells
		if split {
			body--
		}
		if body > 0 {
			glyph := " "
			if useGlyphs {
				glyph = "="
			}
			spans = append(spans, chat.StyledSpan(strings.Repeat(glyph, body-labelWidth(label))+label, on(refillColor)))
		}
		if split {
			spans = append(spans, divider(refillColor))
		}
	}
	if !inline {
		spans = append(spans, suffix())
	}
	return spans
}

// memberHasIdleFiveHour reports whether a weekly member's absent five-hour
// window means a fresh window starts on first use.
func memberHasIdleFiveHour(member *PoolMember, period PoolPeriod) bool {
	_, week := period.(PoolPeriodWeek)
	return member.FiveHour == nil && !member.FiveHourAwaitingReading && member.FiveHourIdle && week
}

// otherLongBlocked reports whether another exhausted long window still
// blocks the member at now.
func otherLongBlocked(member *PoolMember, now uint64) bool {
	until := member.OtherLongBlockedUntil
	return until != nil && *until >= 0 && uint64(*until) > now
}

// fableSameReset reports whether the Fable window resets with the member's
// primary window.
func fableSameReset(member *PoolMember, fable *wiretypes.QuotaWindow) bool {
	if fable.ResetsAtEpochSeconds == nil && member.Reset == nil {
		return ingestOptionEqual(fable.Resets, member.ResetText)
	}
	return ingestOptionEqual(fable.ResetsAtEpochSeconds, member.Reset)
}

// hasFableRow reports whether the member shows a Fable sub-row: it has a
// Fable window, unless it and the week are both known to be spent and reset
// together.
func hasFableRow(member *PoolMember) bool {
	if member.Fable == nil {
		return false
	}
	percent, known := quotaRemainingPercent(member.Fable)
	return !(member.Remaining == 0 && !member.AwaitingReading && !member.FableAwaitingReading && known && percent == 0 &&
		fableSameReset(member, member.Fable))
}

// hairlineBar is a thin bar at width cells, filled to percent in fill: half
// cells in Unicode, whole cells in ASCII.
func hairlineBar(percent uint8, width int, fill chat.Color) []chat.Span {
	palette := chat.ThemePalette()
	var full, empty string
	var halves int
	if chat.ASCII() {
		cells := (int(percent)*width + 50) / 100
		if percent > 0 && width > 0 {
			cells = max(cells, 1)
		}
		if percent < 100 && width >= 2 {
			cells = min(cells, width-1)
		}
		full, empty, halves = "=", "-", cells*2
	} else {
		halves = (int(percent)*width*2 + 50) / 100
		if percent >= 1 && percent < 100 && width > 0 {
			halves = min(max(halves, 1), width*2-1)
		}
		full, empty = "━", "─"
	}
	spans := []chat.Span{chat.StyledSpan(strings.Repeat(full, halves/2), chat.Style{}.Foreground(fill))}
	if halves%2 != 0 {
		spans = append(spans, chat.StyledSpan("╸", chat.Style{}.Foreground(fill)))
	}
	spans = append(spans, chat.StyledSpan(strings.Repeat(empty, width-(halves+1)/2), chat.Style{}.Foreground(palette.Border)))
	return spans
}

// cellWidth is text's width in terminal cells.
func cellWidth(text string) int {
	return chat.RawSpan(text).Width()
}

// quotasPaddedCell is text cut to width cells and padded to fill them.
func quotasPaddedCell(text string, width int) string {
	text = truncateToCells(text, width, TruncatePlain)
	return text + strings.Repeat(" ", max(width-cellWidth(text), 0))
}

// DetailReading is one reading on a detail row: its remaining percentage
// (nil when unknown) and its reset countdown.
type DetailReading struct {
	percent *uint8
	reset   string
}

func newDetailReading(percent *uint8, reset string, awaiting bool) DetailReading {
	if awaiting {
		return DetailReading{reset: l10n.Tc("quota reset", "due")}
	}
	return DetailReading{percent: percent, reset: reset}
}

// fill is the bar colour: the error colour for a low balance, otherwise
// normal.
func (r *DetailReading) fill(normal chat.Color) chat.Color {
	if r.percent != nil && *r.percent >= 1 && *r.percent <= 15 {
		return chat.ThemePalette().Error
	}
	return normal
}

func (r *DetailReading) percentStyle(fill chat.Color, bold bool) chat.Style {
	style := chat.Style{}.Foreground(fill)
	if r.percent == nil || *r.percent == 0 {
		style = chat.Muted()
	}
	if bold {
		return style.Bold()
	}
	return style
}

func (r *DetailReading) spans(barWidth, resetWidth int, fill chat.Color, percentStyle, resetStyle chat.Style) []chat.Span {
	var percent uint8
	if r.percent != nil {
		percent = *r.percent
	}
	spans := hairlineBar(percent, barWidth, fill)
	text := "   ?"
	if r.percent != nil {
		text = fmt.Sprintf("%3d%%", *r.percent)
	}
	spans = append(spans, chat.StyledSpan(" "+text+" ", percentStyle))
	return append(spans, chat.StyledSpan(quotasPaddedCell(r.reset, resetWidth), resetStyle))
}

// fiveHourDetailKind is the variant of FiveHourDetail.
type fiveHourDetailKind int

const (
	fiveHourDetailReading fiveHourDetailKind = iota
	fiveHourDetailDue
	fiveHourDetailReady
	fiveHourDetailUnavailable
)

// FiveHourDetail is what a detail row's 5H column says: a reading, a reset
// due, ready (a fresh window starts on first use), or unavailable. reading,
// and blocked (a longer window blocks use), are set for
// fiveHourDetailReading only.
type FiveHourDetail struct {
	kind    fiveHourDetailKind
	reading DetailReading
	blocked bool
}

// MemberReadings is one member's readings as its detail rows show them.
type MemberReadings struct {
	primary          DetailReading
	fable            *DetailReading
	fiveHour         FiveHourDetail
	otherLongBlocked bool
}

func newMemberReadings(member *PoolMember, period PoolPeriod, now uint64) MemberReadings {
	remaining := member.Remaining
	primary := newDetailReading(&remaining, resetLabel(member.Reset, member.ResetText, now), member.AwaitingReading)
	longBlocked := otherLongBlocked(member, now)
	blocked := longBlocked || (member.Remaining == 0 && !member.AwaitingReading)
	var five FiveHourDetail
	switch {
	case member.FiveHourAwaitingReading:
		five.kind = fiveHourDetailDue
	case member.FiveHour != nil:
		var percent *uint8
		if value, ok := quotaRemainingPercent(member.FiveHour); ok {
			percent = &value
		}
		five = FiveHourDetail{
			kind:    fiveHourDetailReading,
			reading: newDetailReading(percent, resetLabel(member.FiveHour.ResetsAtEpochSeconds, member.FiveHour.Resets, now), false),
			blocked: blocked,
		}
	case !blocked && !member.AwaitingReading && memberHasIdleFiveHour(member, period):
		five.kind = fiveHourDetailReady
	default:
		five.kind = fiveHourDetailUnavailable
	}
	var fable *DetailReading
	if member.Fable != nil && hasFableRow(member) {
		reset := ""
		if member.Fable.ResetsAtEpochSeconds != nil || member.Fable.Resets != nil {
			reset = resetLabel(member.Fable.ResetsAtEpochSeconds, member.Fable.Resets, now)
		}
		var percent *uint8
		if value, ok := quotaRemainingPercent(member.Fable); ok {
			percent = &value
		}
		reading := newDetailReading(percent, reset, member.FableAwaitingReading)
		fable = &reading
	}
	return MemberReadings{primary: primary, fable: fable, fiveHour: five, otherLongBlocked: longBlocked}
}

// PoolDetail is the column layout of an expanded pool's detail rows.
type PoolDetail struct {
	width         int
	nameWidth     int
	primaryBar    int
	primaryReset  int
	fiveBar       int
	fiveReset     int
	bank          int
	gap           int
	wrapSecondary bool
	wrapBank      bool
	readings      []MemberReadings
}

const (
	poolDetailIndent = "    "
	poolDetailMinBar = 6
	// poolDetailReadingSpacing is four cells for the percentage and two
	// spaces.
	poolDetailReadingSpacing = 6
)

func newPoolDetail(pool *QuotaPool, width int, now uint64) PoolDetail {
	period := pool.Key.Period
	readings := make([]MemberReadings, len(pool.Members))
	for m := range pool.Members {
		readings[m] = newMemberReadings(&pool.Members[m], period, now)
	}
	_, fiveHourPeriod := period.(PoolPeriodFiveHour)
	showFiveHour := !fiveHourPeriod && slices.ContainsFunc(readings, func(reading MemberReadings) bool {
		return reading.fiveHour.kind != fiveHourDetailUnavailable
	})
	bank := 0
	for _, member := range pool.Members {
		if member.Banked != nil && *member.Banked > 0 {
			bank = max(bank, max(len(strconv.FormatUint(*member.Banked, 10))+1, cellWidth(l10n.T("BANK"))))
		}
	}
	primaryReset := 0
	for _, reading := range readings {
		primaryReset = max(primaryReset, cellWidth(reading.primary.reset))
		if reading.fable != nil {
			primaryReset = max(primaryReset, cellWidth(reading.fable.reset))
		}
	}
	primaryReset = min(max(primaryReset, 5), 7)
	fiveReset := 0
	if showFiveHour {
		for _, reading := range readings {
			if reading.fiveHour.kind == fiveHourDetailReading {
				fiveReset = max(fiveReset, cellWidth(reading.fiveHour.reading.reset))
			}
		}
		fiveReset = min(max(fiveReset, 5), 7)
	}

	fableName := 0
	if slices.ContainsFunc(readings, func(reading MemberReadings) bool { return reading.fable != nil }) {
		fableName = 9
	}
	desiredName := 0
	for _, member := range pool.Members {
		desiredName = max(desiredName, cellWidth(member.ID))
	}
	desiredName = max(desiredName, fableName)
	boolCount := func(value bool) int {
		if value {
			return 1
		}
		return 0
	}
	primaryTarget, fiveTarget := 16, 0
	if showFiveHour {
		primaryTarget, fiveTarget = 12, 10
	}
	primaryFixed := 4 + poolDetailReadingSpacing + primaryReset
	fiveFixed := 0
	if showFiveHour {
		fiveFixed = poolDetailReadingSpacing + fiveReset
	}
	columns := boolCount(showFiveHour) + boolCount(bank > 0)
	minBars := poolDetailMinBar * (1 + boolCount(showFiveHour))
	fixed := primaryFixed + fiveFixed + bank
	minimumName := min(desiredName, 9)
	nameBudget := func(available int) int {
		preserveName := min(minimumName, max(available-1, 0))
		return min(desiredName, max(max(available-poolDetailMinBar, 0), preserveName))
	}
	var boundedName int
	if columns == 0 {
		boundedName = nameBudget(max(width-primaryFixed, 0))
	} else {
		boundedName = min(desiredName, max(width-(fixed+2*columns+minBars), 0))
	}
	wrapSecondary := columns > 0 && width < minimumName+fixed+2*columns+minBars
	var nameWidth, primaryBar, fiveBar, gap int
	wrapBank := false
	if wrapSecondary {
		nameWidth = nameBudget(max(width-primaryFixed, 0))
		primaryBar = min(primaryTarget, max(width-(nameWidth+primaryFixed), 0))
		available := max(width-(len(poolDetailIndent)+fiveFixed), 0)
		wrapBank = showFiveHour && bank > 0 && available < poolDetailMinBar+2+bank
		bankSpace := 0
		if showFiveHour && bank > 0 && !wrapBank {
			bankSpace = 2 + bank
		}
		fiveBar = min(fiveTarget, max(available-bankSpace, 0))
		gap = 2
	} else {
		gap = 2
		if boundedName+fixed+3*columns+primaryTarget+fiveTarget <= width {
			gap = 3
		}
		available := max(width-(boundedName+fixed+gap*columns), 0)
		if showFiveHour {
			// Share the remaining cells in proportion to each bar's target
			// above its minimum.
			span := primaryTarget + fiveTarget - minBars
			extra := min(available-minBars, span)
			primaryExtra := (extra*(primaryTarget-poolDetailMinBar) + span/2) / span
			primaryBar = poolDetailMinBar + primaryExtra
			fiveBar = poolDetailMinBar + extra - primaryExtra
		} else {
			primaryBar = min(available, primaryTarget)
		}
		nameWidth = boundedName
	}
	return PoolDetail{
		width:         width,
		nameWidth:     nameWidth,
		primaryBar:    primaryBar,
		primaryReset:  primaryReset,
		fiveBar:       fiveBar,
		fiveReset:     fiveReset,
		bank:          bank,
		gap:           gap,
		wrapSecondary: wrapSecondary,
		wrapBank:      wrapBank,
		readings:      readings,
	}
}

func (d *PoolDetail) hasSecondary() bool {
	return d.fiveReset > 0 || d.bank > 0
}

func (d *PoolDetail) primaryEnd() int {
	return d.nameWidth + 4 + d.primaryBar + poolDetailReadingSpacing + d.primaryReset
}

func (d *PoolDetail) fiveWidth() int {
	return d.fiveBar + poolDetailReadingSpacing + d.fiveReset
}

// appendSecondary adds the 5H and BANK columns to a row, or, when they
// wrap, returns them as the lines that follow it.
func (d *PoolDetail) appendSecondary(primary *[]chat.Span, five []chat.Span, bank *chat.Span) []chat.Line {
	var continuation []chat.Span
	var following []chat.Line
	target := primary
	if d.wrapSecondary {
		if len(five) > 0 || (bank != nil && !d.wrapBank) {
			continuation = append(continuation, chat.RawSpan(poolDetailIndent))
		}
		target = &continuation
	} else {
		*primary = append(*primary, chat.RawSpan(strings.Repeat(" ", d.gap)))
	}
	hasFive := len(five) > 0
	*target = append(*target, five...)
	if bank != nil {
		if d.wrapBank {
			following = append(following, chat.LineFrom(chat.RawSpan(poolDetailIndent), *bank))
		} else {
			if hasFive {
				*target = append(*target, chat.RawSpan(strings.Repeat(" ", d.gap)))
			}
			*target = append(*target, *bank)
		}
	}
	if len(continuation) > 0 {
		following = slices.Insert(following, 0, chat.LineFrom(continuation...))
	}
	return following
}

// headers is the column heading lines of the pool's detail rows.
func (d *PoolDetail) headers(period PoolPeriod) []chat.Line {
	title := strings.ToUpper(period.label())
	primary := []chat.Span{chat.StyledSpan(
		strings.Repeat(" ", d.nameWidth+4)+quotasPaddedCell(title, d.primaryEnd()-d.nameWidth-4),
		chat.Muted())}
	var five []chat.Span
	if d.fiveReset > 0 {
		five = []chat.Span{chat.StyledSpan(quotasPaddedCell("5H", d.fiveWidth()), chat.Muted())}
	}
	var bank *chat.Span
	if d.bank > 0 {
		span := chat.StyledSpan(l10n.T("BANK"), chat.Muted())
		bank = &span
	}
	following := d.appendSecondary(&primary, five, bank)
	return slices.Insert(following, 0, chat.LineFrom(primary...))
}

func (d *PoolDetail) fiveHourSpans(five *FiveHourDetail, accent chat.Color) []chat.Span {
	palette := chat.ThemePalette()
	var text string
	var color chat.Color
	switch five.kind {
	case fiveHourDetailReading:
		reading := &five.reading
		fill := reading.fill(accent)
		if five.blocked {
			fill = palette.Muted
		}
		var percentStyle chat.Style
		if reading.percent != nil && *reading.percent == 0 {
			percentStyle = chat.Style{}.Foreground(palette.Error).Bold()
		} else {
			percentStyle = reading.percentStyle(fill, !five.blocked && reading.percent != nil)
		}
		return reading.spans(d.fiveBar, d.fiveReset, fill, percentStyle, chat.Muted())
	case fiveHourDetailDue:
		text, color = l10n.Tc("quota reset", "due"), palette.Warning
	case fiveHourDetailReady:
		text, color = l10n.Tc("quota window", "ready"), palette.Success
	default:
		text, color = "—", palette.Muted
		if chat.ASCII() {
			text = "-"
		}
	}
	return []chat.Span{chat.StyledSpan(quotasPaddedCell(text, d.fiveWidth()), chat.Style{}.Foreground(color))}
}

// dashboardQuotaPreferred reports whether the dashboard holds the login
// preferred.
func dashboardQuotaPreferred(dashboard *DashboardState, id string) bool {
	_, preferred := dashboard.QuotaPreferred[id]
	return preferred
}

// memberLines is a member's detail rows: its reading, the wrapped 5H and
// BANK columns, its Fable sub-row, and its notes.
func (d *PoolDetail) memberLines(member *PoolMember, readings *MemberReadings, selected, refreshing, preferred bool, accent chat.Color) []chat.Line {
	palette := chat.ThemePalette()
	usable := member.Remaining > 0 && !member.AwaitingReading
	var nameStyle chat.Style
	switch {
	case selected:
		nameStyle = chat.Selection(true)
	case usable:
		nameStyle = chat.Style{}.Foreground(palette.Text)
	default:
		nameStyle = chat.Muted()
	}
	selection := " "
	if selected {
		selection = ">"
	}
	spans := []chat.Span{
		chat.StyledSpan(selection+" "+quotasPaddedCell(member.ID, d.nameWidth), nameStyle),
		chat.RawSpan("  "),
	}
	primary := &readings.primary
	fill := primary.fill(accent)
	spans = append(spans, primary.spans(d.primaryBar, d.primaryReset, fill, primary.percentStyle(fill, usable), chat.Muted())...)
	var secondary []chat.Line
	if d.hasSecondary() {
		var five []chat.Span
		if d.fiveReset > 0 {
			five = d.fiveHourSpans(&readings.fiveHour, accent)
		}
		secondary = d.appendSecondary(&spans, five, bankedSpan(member))
	}

	var notes []string
	if refreshing {
		notes = append(notes, l10n.T("refreshing")+chat.ThemeGlyphs().Ellipsis)
	}
	if preferred {
		notes = append(notes, l10n.T("pinned"))
	}
	if member.AwaitingReading {
		notes = append(notes, l10n.T("reset due, awaiting reading"))
	}
	if member.FiveHourAwaitingReading {
		notes = append(notes, l10n.T("5H reset due, awaiting reading"))
	}
	if member.FableAwaitingReading {
		notes = append(notes, l10n.T("Fable reset due, awaiting reading"))
	}
	if readings.otherLongBlocked {
		notes = append(notes, l10n.T("blocked by other limit"))
	}
	if member.Note != nil {
		notes = append(notes, *member.Note)
	}
	// Keep provider-supplied reset text readable without widening the
	// countdown columns.
	fullReset := func(format l10n.Text, reset string, width int) {
		if cellWidth(reset) > width {
			notes = append(notes, l10n.F(format, reset))
		}
	}
	fullReset("Resets %s", primary.reset, d.primaryReset)
	if readings.fable != nil {
		fullReset("Fable resets %s", readings.fable.reset, d.primaryReset)
	}
	if d.fiveReset > 0 && readings.fiveHour.kind == fiveHourDetailReading {
		fullReset("5H resets %s", readings.fiveHour.reading.reset, d.fiveReset)
	}
	note := strings.Join(notes, " · ")
	inlineNote := !d.hasSecondary() && d.primaryEnd()+d.gap+cellWidth(note) <= d.width
	if inlineNote && note != "" {
		spans = append(spans, chat.StyledSpan(strings.Repeat(" ", d.gap)+note, chat.Muted()))
	}
	lines := []chat.Line{chat.LineFrom(spans...)}
	lines = append(lines, secondary...)

	if fable := readings.fable; fable != nil {
		label := "  ↳ fable"
		if chat.ASCII() {
			label = "  > fable"
		}
		blocked := member.Remaining == 0 && !member.AwaitingReading
		labelColor, fill := palette.Warning, fable.fill(palette.Warning)
		if blocked {
			labelColor, fill = palette.Muted, palette.Muted
		}
		sameReset := member.Fable != nil && fableSameReset(member, member.Fable)
		resetColor := palette.Muted
		if sameReset {
			resetColor = palette.Border
		}
		spans := []chat.Span{chat.StyledSpan("  "+quotasPaddedCell(label, d.nameWidth)+"  ", chat.Style{}.Foreground(labelColor))}
		spans = append(spans, fable.spans(d.primaryBar, d.primaryReset, fill,
			fable.percentStyle(fill, !blocked && fable.percent != nil && *fable.percent <= 15),
			chat.Style{}.Foreground(resetColor))...)
		var annotation string
		var annotationColor chat.Color
		switch {
		case blocked && (fable.percent == nil || *fable.percent != 0):
			annotation, annotationColor = l10n.T("week 0%"), palette.Muted
		case !member.AwaitingReading && fable.percent != nil && *fable.percent < member.Remaining:
			marker := "◀"
			if chat.ASCII() {
				marker = "<"
			}
			annotation = l10n.F("%s fable cap", marker)
			annotationColor = palette.Warning
			if fable.percent == nil || *fable.percent <= 15 {
				annotationColor = palette.Error
			}
		}
		if annotation != "" && d.primaryEnd()+d.gap+cellWidth(annotation) <= d.width {
			spans = append(spans, chat.StyledSpan(strings.Repeat(" ", d.gap)+annotation, chat.Style{}.Foreground(annotationColor)))
		}
		lines = append(lines, chat.LineFrom(spans...))
	}

	if !inlineNote && note != "" {
		indent := poolDetailIndent[:min(len(poolDetailIndent), max(d.width-1, 0))]
		for _, text := range wrapNote(note, max(d.width-len(indent), 0)) {
			lines = append(lines, chat.StyledLine(indent+text, chat.Muted()))
		}
	}
	return lines
}

// bankedSpan is the member's banked resets, as the BANK column shows them;
// nil when it has none.
func bankedSpan(member *PoolMember) *chat.Span {
	if member.Banked == nil || *member.Banked == 0 {
		return nil
	}
	symbol := "⟲"
	if chat.ASCII() {
		symbol = "B"
	}
	span := chat.StyledSpan(fmt.Sprintf("%s%d", symbol, *member.Banked), chat.Style{}.Foreground(chat.ThemePalette().Warning).Bold())
	return &span
}

// wrapNote wraps text to width cells, one string per row.
func wrapNote(text string, width int) []string {
	lines := chat.WrapLines([]chat.Line{chat.RawLine(text)}, min(max(width, 1), math.MaxUint16))
	rows := make([]string, len(lines))
	for i, line := range lines {
		rows[i] = line.String()
	}
	return rows
}

// quotaGroupPrefix is the marker of an expandable row: `>` when selected,
// `-` when expanded and `+` when collapsed.
func quotaGroupPrefix(selected, expanded bool) string {
	switch {
	case selected && expanded:
		return ">- "
	case selected:
		return ">+ "
	case expanded:
		return " - "
	default:
		return " + "
	}
}

// QuotaLines is what quotaLines lays out: the pane's lines, the line each
// selectable row starts on (a row can span several), and the lines that
// belong to each profile.
type QuotaLines struct {
	lines       []chat.Line
	poolRows    []QuotaRowLine
	profileRows []ProfileRowLine
}

// QuotaRowLine is a selectable row and one line it occupies (Rust's
// `(QuotaRow, usize)`).
type QuotaRowLine struct {
	Row  QuotaRow
	Line int
}

// ProfileRowLine is a profile id and one line that belongs to it (Rust's
// `(String, usize)`).
type ProfileRowLine struct {
	ID   string
	Line int
}

// quotaLines lays out the Quota pane's content at width cells.
func quotaLines(dashboard *DashboardState, width int, now uint64, focused bool) QuotaLines {
	var laid QuotaLines
	isRefreshing := func(id string) bool {
		_, ok := dashboard.quotaRefreshing[id]
		return ok
	}
	rowStyle := func(selected bool) chat.Style {
		if selected {
			return chat.Selection(true)
		}
		return chat.Style{}
	}
	providers := providerPools(dashboard.config.Get(), dashboard.quotas, &dashboard.quotaProviders, now)
	selection := dashboard.selectedQuotaRow()
	isSelected := func(row QuotaRow) bool { return focused && selection != nil && selection == row }
	for _, provider := range providers {
		accent := providerAccent(provider.Provider)
		laid.lines = append(laid.lines, chat.StyledLine(
			strings.ToUpper(provider.Provider.DisplayName()),
			chat.Style{}.Foreground(accent).Bold()))
		textExpanded := providerTextExpanded(&provider, dashboard.quotaExpanded)
		if row := provider.textHeader(); row != nil {
			selected := isSelected(row)
			summary := providerStatusSummary(&provider, dashboard.quotaRefreshing)
			for index, text := range wrapNote(summary, max(width-3, 0)) {
				laid.poolRows = append(laid.poolRows, QuotaRowLine{Row: row, Line: len(laid.lines)})
				if len(provider.Text) == 1 {
					laid.profileRows = append(laid.profileRows, ProfileRowLine{ID: provider.Text[0].ID, Line: len(laid.lines)})
				}
				prefix := "   "
				if index == 0 {
					prefix = quotaGroupPrefix(selected, textExpanded)
				}
				style := chat.Muted()
				if selected {
					style = chat.Selection(true)
				}
				laid.lines = append(laid.lines, chat.StyledLine(prefix+text, style))
			}
		}
		for p := range provider.Pools {
			pool := &provider.Pools[p]
			var row QuotaRow = QuotaRowPool{Key: pool.Key}
			selected := isSelected(row)
			laid.poolRows = append(laid.poolRows, QuotaRowLine{Row: row, Line: len(laid.lines)})
			expanded := pool.isExpanded(dashboard.quotaExpanded)
			prefix := quotaGroupPrefix(selected, expanded)
			if pool.Label != "" {
				prefix += pool.Label + " "
			}
			barWidth := max(width-cellWidth(prefix), 0)
			spans := []chat.Span{chat.StyledSpan(prefix, rowStyle(selected))}
			spans = append(spans, poolBar(pool, barWidth, now, accent, dashboard.quotaRefreshing)...)
			if len(pool.Members) == 1 {
				laid.profileRows = append(laid.profileRows, ProfileRowLine{ID: pool.Members[0].ID, Line: len(laid.lines)})
			}
			laid.lines = append(laid.lines, chat.LineFrom(spans...))
			if !expanded && len(pool.Members) == 1 && dashboardQuotaPreferred(dashboard, pool.Members[0].ID) {
				laid.profileRows = append(laid.profileRows, ProfileRowLine{ID: pool.Members[0].ID, Line: len(laid.lines)})
				laid.poolRows = append(laid.poolRows, QuotaRowLine{Row: QuotaRowPool{Key: pool.Key}, Line: len(laid.lines)})
				laid.lines = append(laid.lines, chat.StyledLine("  "+l10n.T("pinned"), chat.Muted()))
			}
			if pool.Missing > 0 {
				laid.lines = append(laid.lines, chat.StyledLine(
					l10n.Count(pool.Missing, "  %d profile not reporting", "  %d profiles not reporting", pool.Missing), chat.Muted()))
			}
			if !expanded {
				continue
			}
			detail := newPoolDetail(pool, width, now)
			if detail.hasSecondary() {
				laid.lines = append(laid.lines, detail.headers(pool.Key.Period)...)
			}
			for m := range pool.Members {
				member := &pool.Members[m]
				var row QuotaRow = QuotaRowLane{Key: pool.Key, ID: member.ID}
				selected := isSelected(row)
				_, preferred := dashboard.QuotaPreferred[member.ID]
				for _, line := range detail.memberLines(member, &detail.readings[m], selected, isRefreshing(member.ID), preferred, accent) {
					laid.poolRows = append(laid.poolRows, QuotaRowLine{Row: row, Line: len(laid.lines)})
					laid.profileRows = append(laid.profileRows, ProfileRowLine{ID: member.ID, Line: len(laid.lines)})
					laid.lines = append(laid.lines, line)
				}
			}
		}
		for _, text := range provider.Text {
			if !textExpanded {
				break
			}
			id := text.ID
			label := profileStatus(id, text.Text, dashboard.quotaRefreshing)
			if _, preferred := dashboard.QuotaPreferred[id]; preferred {
				label += " · " + l10n.T("pinned")
			}
			var row QuotaRow = QuotaRowProfile{ID: id}
			selected := isSelected(row)
			for index, wrapped := range wrapNote(l10n.F("%s: %s", id, label), max(width-2, 0)) {
				laid.poolRows = append(laid.poolRows, QuotaRowLine{Row: row, Line: len(laid.lines)})
				laid.profileRows = append(laid.profileRows, ProfileRowLine{ID: id, Line: len(laid.lines)})
				marker := " "
				if selected && index == 0 {
					marker = ">"
				}
				style := chat.Muted()
				if selected {
					style = chat.Selection(true)
				}
				laid.lines = append(laid.lines, chat.StyledLine(marker+" "+wrapped, style))
			}
		}
	}
	if len(laid.lines) == 0 {
		laid.lines = append(laid.lines, chat.StyledLine(l10n.T("Add an agent profile in Settings."), chat.Muted()))
	}
	return laid
}
