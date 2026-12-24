// Port of mj-tui/src/render/quotas.rs tests.

package tui

import (
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"
	uv "github.com/charmbracelet/ultraviolet"

	"github.com/BrokkAi/mjolnir/go/internal/chat"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/wiretypes"
)

// Hard-won: 8253cfeee: tiny refills took their minimum cells from the
// available fill, drawing a 97% pool as 70% of a 20-cell bar.
func TestRefillMinimumCellsNeverShrinkTheAvailableFill(t *testing.T) {
	refills := make([]float64, 6)
	for i := range refills {
		refills[i] = 100.0
	}
	widths := refillWidths(200.0*100.0, refills, 206.0*100.0, 20)
	total := 0
	for _, width := range widths {
		total += width
	}
	if total != 20 {
		t.Fatalf("%v sums to %d", widths, total)
	}
	// 97% of 20 cells; refill segments cannot shrink the available fill.
	if widths[0] < 19 {
		t.Fatalf("%v", widths)
	}
}

// quotaFixture is the recorded provider readings, configured as one
// enabled profile each, with the Quota pane focused, and the time of the
// newest reading.
func quotaFixture(t *testing.T) (*DashboardState, uint64) {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("testdata", "tests", "fixtures", "quota-provider-readings.json"))
	if err != nil {
		t.Fatal(err)
	}
	var quotas map[string]wiretypes.ProfileQuota
	if err := json.Unmarshal(data, &quotas); err != nil {
		t.Fatal(err)
	}
	var now uint64
	for _, quota := range quotas {
		now = max(now, quota.RefreshedAtEpochSeconds)
	}
	testConfig := config()
	testConfig.Profiles = map[string]core.HarnessProfile{}
	for id, quota := range quotas {
		testConfig.Profiles[id] = core.NewHarnessProfile(quota.Harness, "/quota-fixture/"+id)
	}
	dashboard := NewDashboardState(testConfig, core.NewStateState(), quotas)
	dashboard.quotaProviders.settle()
	dashboard.focus = FocusQuota
	return dashboard, now
}

// captureQuotas draws the Quota pane alone and appends its text, then its
// background runs: labels can cover fill glyphs, so backgrounds and
// modifiers keep monochrome fill boundaries part of the surface contract.
func captureQuotas(output *strings.Builder, label string, dashboard *DashboardState, now uint64, width, height int) {
	terminal := newRenderTerminal(width, height)
	terminal.draw(func(frame *chat.Frame) {
		renderQuotasAt(frame, frame.Area(), dashboard, nil, now)
		if chat.ASCII() {
			chat.FoldBufferToASCII(frame.Buffer())
		}
	})
	buffer := terminal.buffer
	fmt.Fprintf(output, "=== %s (%dx%d) ===\n", label, width, height)
	for y := range height {
		var row strings.Builder
		for x := range width {
			row.WriteString(renderCellSymbol(buffer, x, y))
		}
		fmt.Fprintf(output, "%s\n", strings.TrimRight(row.String(), " \t\n\r"))
	}
	output.WriteString("background runs (x..end, colour):\n")
	for y := range height {
		var runs []string
		start := 0
		for x := 1; x <= width; x++ {
			startStyle := renderCellStyle(buffer, start, y)
			if x == width {
				runs = append(runs, fmt.Sprintf("%d..%d %#v %#v", start, x, startStyle.Bg, startStyle.AddModifier))
				break
			}
			style := renderCellStyle(buffer, x, y)
			if style.Bg != startStyle.Bg || style.AddModifier != startStyle.AddModifier {
				runs = append(runs, fmt.Sprintf("%d..%d %#v %#v", start, x, startStyle.Bg, startStyle.AddModifier))
				start = x
			}
		}
		fmt.Fprintf(output, "%d: %s\n", y, strings.Join(runs, ", "))
	}
}

// quotasAllPoolGroups is every pool of the dashboard's quota, as the sorted
// set of expanded groups holds them.
func quotasAllPoolGroups(dashboard *DashboardState) []QuotaGroup {
	var groups []QuotaGroup
	for _, provider := range dashboard.quotaPools() {
		for _, pool := range provider.Pools {
			groups = append(groups, QuotaGroupPool{Key: pool.Key})
		}
	}
	slices.SortFunc(groups, compareQuotaGroups)
	return slices.Compact(groups)
}

// quotasRowIndex is the index of the first quota row matching match; it
// fails the test when none does.
func quotasRowIndex(t *testing.T, dashboard *DashboardState, match func(QuotaRow) bool) int {
	t.Helper()
	index := slices.IndexFunc(dashboard.quotaRows(), match)
	if index < 0 {
		t.Fatalf("no matching quota row in %#v", dashboard.quotaRows())
	}
	return index
}

// quotasLaneOf matches the lane of profile id in any pool.
func quotasLaneOf(id string) func(QuotaRow) bool {
	return func(row QuotaRow) bool {
		lane, ok := row.(QuotaRowLane)
		return ok && lane.ID == id
	}
}

func TestPreferredProfileIsMarkedInExpandedQuotaRows(t *testing.T) {
	dashboard, now := quotaFixture(t)
	for id := range dashboard.config.Get().Profiles {
		if id != "claude2" {
			delete(dashboard.config.Mut().Profiles, id)
		}
	}
	dashboard.SetQuotaSnapshot(wiretypes.QuotaSnapshot{
		Reports:           maps.Clone(dashboard.quotas),
		PreferredProfiles: map[string]struct{}{"claude2": {}},
	})
	dashboard.quotaExpanded = quotasAllPoolGroups(dashboard)
	var output strings.Builder
	captureQuotas(&output, "preferred expanded profile", dashboard, now, 132, 30)
	if !strings.Contains(output.String(), "claude2") || !strings.Contains(output.String(), "pinned") {
		t.Fatal(output.String())
	}
	dashboard.QuotaPreferred = map[string]struct{}{}
	output.Reset()
	captureQuotas(&output, "unpreferred profile", dashboard, now, 132, 30)
	if strings.Contains(output.String(), "pinned") {
		t.Fatal(output.String())
	}
}

// Hard-won: quota review: an indexed accent cannot be tinted, so filled and spent cells matched.
func TestIndexedAccentMarksFilledCellsApartFromSpentOnes(t *testing.T) {
	chat.WithSymbols(core.SymbolSetUnicode, func() {
		chat.WithTheme(core.UiThemeTerminalLight, func() {
			dashboard, now := quotaFixture(t)
			pool := dashboard.quotaPools()[0].Pools[0]
			pool.Members = pool.Members[:1]
			pool.Members[0].Remaining = 50
			pool.Members[0].AwaitingReading = false
			pool.Remaining = 50
			accent := chat.ThemePalette().Muted
			if _, _, _, rgb := accent.RGB(); rgb {
				t.Fatal("the accent is not RGB")
			}
			spans := poolBar(&pool, 20, now, accent, map[string]struct{}{})
			find := func(glyph string) chat.Span {
				index := slices.IndexFunc(spans, func(span chat.Span) bool { return strings.Contains(span.Content, glyph) })
				if index < 0 {
					t.Fatalf("no %q span in %#v", glyph, spans)
				}
				return spans[index]
			}
			available, refill := find("█"), find("=")
			// Filled and spent cells must look different: glyph or colour.
			look := func(span chat.Span) [3]any {
				first, _ := quotasFirstRune(span.Content)
				return [3]any{first, span.Style.Fg, span.Style.Bg}
			}
			if look(available) == look(refill) {
				t.Fatalf("filled %#v and spent %#v look alike", available, refill)
			}
		})
	})
}

// quotasFirstRune is the first character of text.
func quotasFirstRune(text string) (rune, bool) {
	for _, character := range text {
		return character, true
	}
	return 0, false
}

// quotasLinesText is the Quota pane's lines at width, joined by newlines.
func quotasLinesText(dashboard *DashboardState, width int, now uint64) string {
	lines := quotaLines(dashboard, width, now, true).lines
	text := make([]string, len(lines))
	for i, line := range lines {
		text[i] = line.String()
	}
	return strings.Join(text, "\n")
}

// quotasEditReport changes the dashboard's report for id in place, as Rust's
// `dashboard.quotas.get_mut(id).unwrap()` does.
func quotasEditReport(t *testing.T, dashboard *DashboardState, id string, edit func(quota *wiretypes.ProfileQuota)) {
	t.Helper()
	quota, ok := dashboard.quotas[id]
	if !ok {
		t.Fatalf("no report for %s", id)
	}
	quota.Windows = slices.Clone(quota.Windows)
	edit(&quota)
	dashboard.quotas[id] = quota
}

func TestCollapsedQuotaPoolHidesNarrowRefillsBankedProfilesAndNotes(t *testing.T) {
	dashboard, now := quotaFixture(t)
	ids := []string{"claude2", "claude5", "claude6", "claude7", "claude-aws", "claude-login"}
	quotasRetainProfiles(dashboard, func(id string) bool { return slices.Contains(ids, id) })
	quotasEditReport(t, dashboard, "claude2", func(quota *wiretypes.ProfileQuota) {
		reset := int64(now) - 1
		quota.Windows[0].ResetsAtEpochSeconds = &reset
	})
	quotasEditReport(t, dashboard, "claude5", func(banked *wiretypes.ProfileQuota) {
		remaining := uint8(100)
		banked.Windows[1].RemainingPercent = &remaining
		extra := "Booster balance"
		banked.Extra = &extra
	})
	quotasEditReport(t, dashboard, "claude7", func(quota *wiretypes.ProfileQuota) {
		remaining := uint8(99)
		quota.Windows[0].RemainingPercent = &remaining
	})

	render := func(width int) string { return quotasLinesText(dashboard, width, now) }
	collapsed := render(22)
	for _, id := range ids {
		if strings.Contains(collapsed, id) {
			t.Fatalf("%s shows while collapsed:\n%s", id, collapsed)
		}
	}
	if !strings.Contains(collapsed, "2 profiles not reporting") {
		t.Fatalf("%s", collapsed)
	}
	if rows := dashboard.quotaRows(); len(rows) != 1 {
		t.Fatalf("rows %#v", rows)
	}
	dashboard.toggleQuotaPool()
	expanded := render(26)
	for _, label := range []string{"claude2", "claude5", "claude-aws", "claude-login", "Booster balance", "pay-per-use"} {
		if !strings.Contains(expanded, label) {
			t.Fatalf("%s missing:\n%s", label, expanded)
		}
	}
	if count := strings.Count(expanded, "Booster balance"); count != 1 {
		t.Fatalf("Booster balance %d times:\n%s", count, expanded)
	}
	dashboard.quotaSelection = QuotaRowProfile{ID: "claude-login"}
	dashboard.toggleQuotaPool()
	if _, ok := dashboard.selectedQuotaRow().(QuotaRowPool); !ok {
		t.Fatalf("selected %#v", dashboard.selectedQuotaRow())
	}
	if again := render(22); again != collapsed {
		t.Fatalf("%s\n!=\n%s", again, collapsed)
	}
}

func TestProviderTextQuotaHeaderTogglesWithKeyboardAndWrappedMouseHit(t *testing.T) {
	dashboard, now := quotaFixture(t)
	quotasRetainProfiles(dashboard, func(id string) bool { return id == "claude5" || id == "dsh" })
	unreadable := dashboard.quotas["claude-login"]
	unreadable.Windows = slices.Clone(unreadable.Windows)
	unreadable.ProfileID = "claude5"
	extra := "Log in again to check usage"
	unreadable.Extra = &extra
	reading, ok := dashboard.quotas["claude5"]
	if !ok {
		t.Fatal("claude5's reading")
	}
	dashboard.quotas["claude5"] = unreadable
	var header QuotaRow = QuotaRowProviderText{Provider: core.QuotaProviderAnthropic{}}
	dashboard.quotaSelection = header

	hasClaude5 := func() bool {
		return slices.Contains(dashboard.quotaRows(), QuotaRow(QuotaRowProfile{ID: "claude5"}))
	}
	dashboard.handleDashboardKey(key(tea.KeyEnter))
	if !hasClaude5() {
		t.Fatalf("rows %#v", dashboard.quotaRows())
	}
	if row := dashboard.selectedQuotaRow(); row != header {
		t.Fatalf("selected %#v", row)
	}
	var output strings.Builder
	captureQuotas(&output, "wrapped status", dashboard, now, 30, 22)
	var headerAreas []uv.Rectangle
	for _, area := range dashboard.quotaPoolAreas {
		if area.First == header {
			headerAreas = append(headerAreas, area.Second)
		}
	}
	if len(headerAreas) < 2 {
		t.Fatalf("header areas %#v", headerAreas)
	}
	continuation := headerAreas[1]
	if !slices.ContainsFunc(dashboard.quotaRowAreas, func(area wiretypes.DaemonPair[string, uv.Rectangle]) bool {
		return area.First == "claude5" && area.Second == continuation
	}) {
		t.Fatalf("row areas %#v", dashboard.quotaRowAreas)
	}
	dashboard.HandleMouse(mouseAt(tea.MouseClickMsg{Button: tea.MouseLeft}, continuation.Min))
	if hasClaude5() {
		t.Fatalf("rows %#v", dashboard.quotaRows())
	}
	if row := dashboard.selectedQuotaRow(); row != header {
		t.Fatalf("selected %#v", row)
	}
	if rows := dashboard.quotaRows(); len(rows) != 2 {
		t.Fatalf("rows %#v", rows)
	}

	dashboard.ApplyQuota(reading)
	if pool, ok := dashboard.selectedQuotaRow().(QuotaRowPool); !ok || pool.Key.Provider != (core.QuotaProviderAnthropic{}) {
		t.Fatalf("selected %#v", dashboard.selectedQuotaRow())
	}
	dashboard.ApplyQuota(unreadable)
	if row := dashboard.selectedQuotaRow(); row != header {
		t.Fatalf("selected %#v", row)
	}
}

// Hard-won: db4dc77c9: refresh reordered pool lanes and stranded selection on another profile.
func TestQuotaLaneSelectionSurvivesRefreshByIdentity(t *testing.T) {
	dashboard, now := quotaFixture(t)
	poolKey, _ := dashboard.quotaRows()[0].pool()
	dashboard.toggleQuotaPool()
	dashboard.handleDashboardKey(key(tea.KeyDown))
	var selected QuotaRow = QuotaRowLane{Key: poolKey, ID: "claude2"}
	if row := dashboard.selectedQuotaRow(); row != selected {
		t.Fatalf("selected %#v", row)
	}
	before := dashboard.selectionFor(FocusQuota)
	var ignored strings.Builder
	captureQuotas(&ignored, "before refresh", dashboard, now, 60, 6)
	previousOffset := dashboard.quotaScroll
	dashboard.recenterOnSelection = nil
	dashboard.SetQuotas(maps.Clone(dashboard.quotas))
	captureQuotas(&ignored, "unchanged refresh", dashboard, now, 60, 6)
	if dashboard.quotaScroll != previousOffset {
		t.Fatalf("scroll %d, was %d", dashboard.quotaScroll, previousOffset)
	}
	// A wheel offset away from the selection survives a stationary refresh.
	dashboard.quotaScroll = 0
	dashboard.recenterOnSelection = nil
	dashboard.SetQuotas(maps.Clone(dashboard.quotas))
	captureQuotas(&ignored, "wheel then refresh", dashboard, now, 60, 6)
	if dashboard.quotaScroll != 0 {
		t.Fatalf("scroll %d", dashboard.quotaScroll)
	}
	reports := maps.Clone(dashboard.quotas)
	claude2 := reports["claude2"]
	claude2.Windows = slices.Clone(claude2.Windows)
	resets := int64(now) + 10*86400
	claude2.Windows[0].ResetsAtEpochSeconds = &resets
	reports["claude2"] = claude2
	dashboard.SetQuotaSnapshot(wiretypes.QuotaSnapshot{Reports: reports})
	if row := dashboard.selectedQuotaRow(); row != selected {
		t.Fatalf("selected %#v", row)
	}
	if dashboard.selectionFor(FocusQuota) == before {
		t.Fatal("the reordered lane moved")
	}
	captureQuotas(&ignored, "reordered refresh", dashboard, now, 60, 6)
	if !slices.ContainsFunc(dashboard.quotaPoolAreas, func(area wiretypes.DaemonPair[QuotaRow, uv.Rectangle]) bool {
		return dashboard.selectedQuotaRow() == area.First
	}) {
		t.Fatal("the selected lane is on screen")
	}
	if dashboard.quotaScroll <= previousOffset {
		t.Fatalf("scroll %d, was %d", dashboard.quotaScroll, previousOffset)
	}
	reports = maps.Clone(dashboard.quotas)
	delete(reports, "claude2")
	dashboard.SetQuotas(reports)
	// Hard-won: quota review: a profile whose row changed type lost its
	// selection to the first row, so `e` renamed another profile.
	if row := dashboard.selectedQuotaRow(); row != (QuotaRowProfile{ID: "claude2"}) {
		t.Fatalf("selected %#v", row)
	}
	dashboard.quotaSelection = QuotaRowPool{Key: poolKey}
	dashboard.handleDashboardKey(key(tea.KeyDown))
	if _, lane := dashboard.selectedQuotaRow().(QuotaRowLane); !lane {
		t.Fatalf("selected %#v", dashboard.selectedQuotaRow())
	}
	dashboard.handleDashboardKey(key(tea.KeyEnter))
	if row := dashboard.selectedQuotaRow(); row != (QuotaRowPool{Key: poolKey}) {
		t.Fatalf("selected %#v", row)
	}
	if slices.Contains(dashboard.quotaExpanded, QuotaGroup(QuotaGroupPool{Key: poolKey})) {
		t.Fatal("Enter on a lane collapses its pool")
	}
}

// Hard-won: quota review: clicks used stale positions after a quota refresh reordered rows.
func TestQuotaClickUsesRenderedIdentityAfterSnapshotChanges(t *testing.T) {
	dashboard, now := quotaFixture(t)
	dashboard.toggleQuotaPool()
	var ignored strings.Builder
	captureQuotas(&ignored, "click", dashboard, now, 132, 40)
	index := slices.IndexFunc(dashboard.quotaPoolAreas, func(area wiretypes.DaemonPair[QuotaRow, uv.Rectangle]) bool {
		return quotasLaneOf("claude5")(area.First)
	})
	if index < 0 {
		t.Fatal("claude5's lane is on screen")
	}
	identity, area := dashboard.quotaPoolAreas[index].First, dashboard.quotaPoolAreas[index].Second
	click := mouseAt(tea.MouseClickMsg{Button: tea.MouseLeft}, area.Min)
	reports := maps.Clone(dashboard.quotas)
	claude5 := reports["claude5"]
	claude5.Windows = slices.Clone(claude5.Windows)
	for i := range claude5.Windows {
		resets := int64(now)
		claude5.Windows[i].ResetsAtEpochSeconds = &resets
	}
	reports["claude5"] = claude5
	dashboard.SetQuotas(reports)
	dashboard.HandleMouse(click)
	if row := dashboard.selectedQuotaRow(); row != identity {
		t.Fatalf("selected %#v, want %#v", row, identity)
	}
	reports = maps.Clone(dashboard.quotas)
	delete(reports, "claude5")
	dashboard.SetQuotas(reports)
	selection := dashboard.selectedQuotaRow()
	dashboard.HandleMouse(click)
	if row := dashboard.selectedQuotaRow(); row != selection {
		t.Fatalf("selected %#v, want %#v", row, selection)
	}
}

// quotasSymbolsName is the Debug name of a symbol set.
func quotasSymbolsName(symbols core.SymbolSet) string {
	if symbols == core.SymbolSetAscii {
		return "Ascii"
	}
	return "Unicode"
}

// quotasKeyName is crossterm's KeyCode Debug for the keys the golden presses.
func quotasKeyName(code rune) string {
	switch code {
	case tea.KeyUp:
		return "Up"
	case tea.KeyPgDown:
		return "PageDown"
	}
	return string(code)
}

// window is a QuotaWindow with only the fields the goldens set.
func quotasWindow(label string, remaining *uint8, duration *int64, resetsAt *int64) wiretypes.QuotaWindow {
	return wiretypes.QuotaWindow{
		Label:                label,
		RemainingPercent:     remaining,
		DurationSeconds:      duration,
		ResetsAtEpochSeconds: resetsAt,
	}
}

// quotasRetainProfiles keeps only the configured profiles keep accepts.
func quotasRetainProfiles(dashboard *DashboardState, keep func(id string) bool) {
	profiles := dashboard.config.Mut().Profiles
	for id := range profiles {
		if !keep(id) {
			delete(profiles, id)
		}
	}
}

func TestGoldenQuotaProviderPools(t *testing.T) {
	var output strings.Builder
	percent := func(value uint8) *uint8 { return &value }
	seconds := func(value int64) *int64 { return &value }
	text := func(value string) *string { return &value }
	enter := key(tea.KeyEnter)
	editQuota := func(dashboard *DashboardState, id string, edit func(quota *wiretypes.ProfileQuota)) {
		quota, ok := dashboard.quotas[id]
		if !ok {
			t.Fatalf("no report for %s", id)
		}
		quota.Windows = slices.Clone(quota.Windows)
		edit(&quota)
		dashboard.quotas[id] = quota
	}
	for _, symbols := range []core.SymbolSet{core.SymbolSetUnicode, core.SymbolSetAscii} {
		name := quotasSymbolsName(symbols)
		chat.WithSymbols(symbols, func() {
			chat.WithTheme(core.UiThemeDarcula, func() {
				dashboard, now := quotaFixture(t)
				captureQuotas(&output, name+" collapsed", dashboard, now, 132, 23)
				captureQuotas(&output, name+" narrow collapsed", dashboard, now, 60, 30)
				// Show missing and cached readings through the daemon's
				// probing snapshot.
				reports := maps.Clone(dashboard.quotas)
				refreshing := maps.Clone(reports)
				delete(refreshing, "claude2")
				dashboard.SetQuotaSnapshot(wiretypes.QuotaSnapshot{
					Reports: refreshing,
					Probing: map[string]struct{}{"claude2": {}, "claude5": {}, "claude6": {}},
				})
				captureQuotas(&output, name+" missing and cached readings while probing", dashboard, now, 132, 24)
				dashboard.SetQuotaSnapshot(wiretypes.QuotaSnapshot{Reports: reports})
				// Exercise the actual key dispatch and selection transition.
				dashboard.handleDashboardKey(enter)
				if len(dashboard.quotaExpanded) != 1 {
					t.Fatalf("%d expanded", len(dashboard.quotaExpanded))
				}
				google := quotasRowIndex(t, dashboard, func(row QuotaRow) bool {
					pool, ok := row.(QuotaRowPool)
					return ok && pool.Key.HasScope && pool.Key.Scope == "gemini"
				})
				dashboard.setSelectionFor(FocusQuota, google)
				dashboard.handleDashboardKey(enter)
				if len(dashboard.quotaExpanded) != 2 {
					t.Fatalf("%d expanded", len(dashboard.quotaExpanded))
				}
				dashboard.setSelectionFor(FocusQuota, 0)
				captureQuotas(&output, name+" expanded Anthropic and Gemini", dashboard, now, 132, 36)
				dashboard.handleDashboardKey(enter)
				if len(dashboard.quotaExpanded) != 1 {
					t.Fatalf("%d expanded", len(dashboard.quotaExpanded))
				}
				dashboard.handleDashboardKey(enter)
				if len(dashboard.quotaExpanded) != 2 {
					t.Fatalf("%d expanded", len(dashboard.quotaExpanded))
				}
				captureQuotas(&output, name+" narrow expanded", dashboard, now, 60, 15)
				captureQuotas(&output, name+" narrow expanded full Anthropic", dashboard, now, 60, 40)
				captureQuotas(&output, name+" wrapped columns below minimum width", dashboard, now, 44, 32)
				dashboard.quotaExpanded = quotasAllPoolGroups(dashboard)
				dashboard.setSelectionFor(FocusQuota, 0)
				captureQuotas(&output, name+" all periods and status labels", dashboard, now, 132, 68)
				dashboard.quotaExpanded = nil
				rows := dashboard.quotaRows()
				lastPool := -1
				for index, row := range rows {
					if _, ok := row.(QuotaRowPool); ok {
						lastPool = index
					}
				}
				if lastPool < 0 {
					t.Fatal("a pool row")
				}
				dashboard.setSelectionFor(FocusQuota, lastPool)
				dashboard.handleDashboardKey(enter)
				dashboard.handleDashboardKey(key(tea.KeyEnd))
				if _, ok := dashboard.selectedQuotaRow().(QuotaRowProfile); !ok {
					t.Fatalf("selected %#v", dashboard.selectedQuotaRow())
				}
				dashboard.handleDashboardKey(key(tea.KeyUp))
				if !quotasLaneOf("muse6")(dashboard.selectedQuotaRow()) {
					t.Fatalf("selected %#v", dashboard.selectedQuotaRow())
				}
				lastPoolKey, _ := dashboard.selectedQuotaRow().pool()
				captureQuotas(&output, name+" last pool final lane in short pane", dashboard, now, 132, 5)
				laneIndex := quotasRowIndex(t, dashboard, quotasLaneOf("muse5"))
				areaIndex := slices.IndexFunc(dashboard.quotaPoolAreas, func(area wiretypes.DaemonPair[QuotaRow, uv.Rectangle]) bool {
					return area.First == dashboard.quotaRows()[laneIndex]
				})
				if areaIndex < 0 {
					t.Fatal("muse5's lane is on screen")
				}
				area := dashboard.quotaPoolAreas[areaIndex].Second
				dashboard.HandleMouse(mouseAt(tea.MouseClickMsg{Button: tea.MouseLeft}, area.Min))
				if !quotasLaneOf("muse5")(dashboard.selectedQuotaRow()) {
					t.Fatalf("selected %#v", dashboard.selectedQuotaRow())
				}
				dashboard.handleDashboardKey(enter)
				if row := dashboard.selectedQuotaRow(); row != (QuotaRowPool{Key: lastPoolKey}) {
					t.Fatalf("selected %#v", row)
				}
				dashboard.quotaExpanded = nil
				short := quotasRowIndex(t, dashboard, func(row QuotaRow) bool {
					pool, ok := row.(QuotaRowPool)
					_, fiveHour := pool.Key.Period.(PoolPeriodFiveHour)
					return ok && fiveHour
				})
				dashboard.setSelectionFor(FocusQuota, short)
				captureQuotas(&output, name+" six-cell full and spent segments", dashboard, now, 30, 6)
			})
		})
	}
	chat.WithSymbols(core.SymbolSetUnicode, func() {
		chat.WithTheme(core.UiThemeMono, func() {
			dashboard, now := quotaFixture(t)
			dashboard.toggleQuotaPool()
			captureQuotas(&output, "monochrome expanded Anthropic", dashboard, now, 132, 30)
			dashboard.quotaExpanded = nil
			short := quotasRowIndex(t, dashboard, func(row QuotaRow) bool {
				pool, ok := row.(QuotaRowPool)
				_, fiveHour := pool.Key.Period.(PoolPeriodFiveHour)
				return ok && fiveHour
			})
			dashboard.setSelectionFor(FocusQuota, short)
			captureQuotas(&output, "monochrome six-cell full and spent segments", dashboard, now, 30, 6)
		})
	})
	chat.WithSymbols(core.SymbolSetUnicode, func() {
		dashboard, now := quotaFixture(t)
		page := "https://accounts.google.com/v3/signin/continue?plt=FAKE"
		dashboard.focus = FocusQuota
		if _, hidden := accountVerifiable(dashboard).(AvailabilityHidden); !hidden {
			t.Fatal("a working profile offers account verification")
		}
		for _, id := range []string{"gemini", "gemini2"} {
			editQuota(dashboard, id, func(quota *wiretypes.ProfileQuota) {
				quota.Windows, quota.Error, quota.AccountVerificationURL = nil, text("account verification required"), &page
			})
		}
		dashboard.setSelectionFor(FocusQuota, quotasRowIndex(t, dashboard, func(row QuotaRow) bool {
			header, ok := row.(QuotaRowProviderText)
			return ok && header.Provider == core.QuotaProvider(core.QuotaProviderGoogle{})
		}))
		dashboard.handleDashboardKey(enter)
		dashboard.setSelectionFor(FocusQuota, quotasRowIndex(t, dashboard, func(row QuotaRow) bool {
			return row == QuotaRow(QuotaRowProfile{ID: "gemini"})
		}))
		captureQuotas(&output, "accounts waiting for verification", dashboard, now, 60, 34)
		if action := dashboard.handleDashboardKey(key('v')); action != (DashboardActionVerifyAccount{URL: page}) {
			t.Fatalf("v returned %#v", action)
		}
	})
	chat.WithSymbols(core.SymbolSetUnicode, func() {
		dashboard, now := quotaFixture(t)
		reports := maps.Clone(dashboard.quotas)
		claude7 := reports["claude7"]
		claude7.Windows = slices.Clone(claude7.Windows)
		claude7.Windows[0].RemainingPercent = percent(3)
		reports["claude7"] = claude7
		claude5 := reports["claude5"]
		claude5.Extra = text("Refreshing the subscription reading is currently unavailable. The provider refused the latest check. The last reading is still shown.")
		reports["claude5"] = claude5
		long := reports["claude4"]
		delete(reports, "claude4")
		longID := "claude-with-an-extremely-long-profile-name-that-must-not-hide-readings"
		long.ProfileID = longID
		reports[longID] = long
		profiles := dashboard.config.Mut().Profiles
		profile := profiles["claude4"]
		delete(profiles, "claude4")
		profiles[longID] = profile
		dashboard.quotaProviders = providerDiscoveryStart(dashboard.config.Get())
		dashboard.quotaProviders.settle()
		dashboard.SetQuotas(reports)
		dashboard.toggleQuotaPool()
		captureQuotas(&output, "small balance and long profile at narrow width", dashboard, now, 60, 40)
		lane := quotasRowIndex(t, dashboard, quotasLaneOf("claude5"))
		laneRow := dashboard.quotaRows()[lane]
		laid := quotaLines(dashboard, 58, now, true)
		var laneLines []int
		for _, poolRow := range laid.poolRows {
			if poolRow.Row == laneRow {
				laneLines = append(laneLines, poolRow.Line)
			}
		}
		if len(laneLines) < 2 {
			t.Fatalf("Claude's Fable line has no selection row: %#v", laneLines)
		}
		fable := laneLines[1]
		if line := laid.lines[fable].String(); !strings.HasPrefix(line, "    ↳ fable") {
			t.Fatalf("%q", line)
		}
		if !slices.Contains(laid.profileRows, ProfileRowLine{ID: "claude5", Line: fable}) {
			t.Fatalf("profile rows %#v", laid.profileRows)
		}
		dashboard.setSelectionFor(FocusQuota, lane)
		captureQuotas(&output, "selected wrapped lane in short viewport", dashboard, now, 60, 6)
		recenter := FocusQuota
		dashboard.recenterOnSelection = &recenter
		captureQuotas(&output, "wrapped lane first line in one-line viewport", dashboard, now, 60, 3)
		selection := dashboard.selectedQuotaRow()
		first := dashboard.quotaScroll
		dashboard.paneAreas = &[dashboardPaneCount]uv.Rectangle{{}, {}, uv.Rect(0, 0, 60, 3)}
		for step := 1; step <= 2; step++ {
			dashboard.HandleMouse(mouseAt(tea.MouseWheelMsg{Button: tea.MouseWheelDown}, uv.Pos(10, 1)))
			captureQuotas(&output, fmt.Sprintf("wrapped lane wheel continuation %d", step), dashboard, now, 60, 3)
			if dashboard.quotaScroll != first+step {
				t.Fatalf("scroll %d, want %d", dashboard.quotaScroll, first+step)
			}
			if row := dashboard.selectedQuotaRow(); row != selection {
				t.Fatalf("selected %#v", row)
			}
		}
		// Hard-won: quota review: keyboard-only users could not reach the rest of a wrapped note.
		for _, press := range []struct {
			code rune
			step int
		}{{tea.KeyUp, 1}, {tea.KeyUp, 2}, {tea.KeyPgDown, 1}} {
			dashboard.handleDashboardKey(key(press.code))
			captureQuotas(&output, fmt.Sprintf("wrapped lane key continuation %s %d", quotasKeyName(press.code), press.step), dashboard, now, 60, 3)
			if row := dashboard.selectedQuotaRow(); row != selection {
				t.Fatalf("selected %#v", row)
			}
		}
		if dashboard.quotaScroll != first+1 {
			t.Fatalf("scroll %d, want %d", dashboard.quotaScroll, first+1)
		}
		dashboard.quotaExpanded = quotasAllPoolGroups(dashboard)
		moonshot := quotasRowIndex(t, dashboard, quotasLaneOf("kimi"))
		dashboard.setSelectionFor(FocusQuota, moonshot)
		captureQuotas(&output, "Month and 5H with booster notice", dashboard, now, 100, 12)
		editQuota(dashboard, "kimi", func(kimi *wiretypes.ProfileQuota) {
			kimi.Windows = slices.DeleteFunc(kimi.Windows, func(window wiretypes.QuotaWindow) bool { return window.Label == "5H" })
		})
		captureQuotas(&output, "Month without 5H shows the booster notice inline", dashboard, now, 94, 12)
		reports = maps.Clone(dashboard.quotas)
		quotasRetainProfiles(dashboard, func(id string) bool { return id == "codex-short-full" || id == "codex-short-spent" })
		for id := range reports {
			if id != "codex-short-full" {
				delete(reports, id)
			}
		}
		dashboard.SetQuotaSnapshot(wiretypes.QuotaSnapshot{
			Reports: reports,
			Probing: map[string]struct{}{"codex-short-spent": {}},
		})
		dashboard.setSelectionFor(FocusQuota, 0)
		captureQuotas(&output, "full balance with one missing subscription", dashboard, now, 70, 9)
		minimized := minimizedQuotaLine(dashboard, 110, false, now)
		// Hard-won: quota review: Kimi's Week balance vanished behind its Month window.
		dashboard, now = quotaFixture(t)
		quotasRetainProfiles(dashboard, func(id string) bool { return id == "kimi" || id == "claude2" || id == "grok" })
		editQuota(dashboard, "kimi", func(kimi *wiretypes.ProfileQuota) {
			week := kimi.Windows[0]
			week.Label = "Week"
			week.RemainingPercent = percent(25)
			week.ResetsAtEpochSeconds = seconds(int64(now) + 3*3600)
			kimi.Windows = append(kimi.Windows, week)
		})
		// The cached reset has passed with no newer reading.
		editQuota(dashboard, "claude2", func(stale *wiretypes.ProfileQuota) {
			stale.Windows[0].RemainingPercent = percent(80)
			stale.Windows[0].ResetsAtEpochSeconds = seconds(int64(now) - 600)
			stale.RefreshedAtEpochSeconds = now - 3600
		})
		dashboard.SetQuotas(maps.Clone(dashboard.quotas))
		dashboard.quotaExpanded = quotasAllPoolGroups(dashboard)
		dashboard.setSelectionFor(FocusQuota, 0)
		captureQuotas(&output, "Week and Month pools, and a reset due without a reading", dashboard, now, 100, 20)
		// Judge staleness on the fixture's clock, not the wall clock.
		pools := providerPools(dashboard.config.Get(), dashboard.quotas, &dashboard.quotaProviders, now)
		moonshotIndex := slices.IndexFunc(pools, func(provider ProviderQuota) bool {
			return provider.Provider == core.QuotaProviderMoonshot{}
		})
		if moonshotIndex < 0 {
			t.Fatal("the Moonshot provider")
		}
		var periods []string
		for _, pool := range pools[moonshotIndex].Pools {
			periods = append(periods, fmt.Sprintf("%s %d", pool.Key.Period.label(), pool.Remaining))
		}
		if !slices.Equal(periods, []string{"week 25", "Month 40"}) {
			t.Fatalf("%q", periods)
		}
		// Hard-won: quota review: foreground over a light fill used the theme's near-white colour.
		chat.WithSymbols(core.SymbolSetAscii, func() {
			chat.WithTheme(core.UiThemeMidnight, func() {
				terminal := newRenderTerminal(100, 20)
				terminal.draw(func(frame *chat.Frame) {
					renderQuotasAt(frame, frame.Area(), dashboard, nil, now)
				})
				light := providerAccent(core.QuotaProviderXAI{})
				var filled []chat.Style
				for y := range 20 {
					for x := range 100 {
						if style := renderCellStyle(terminal.buffer, x, y); style.Bg == light && renderCellSymbol(terminal.buffer, x, y) == "#" {
							filled = append(filled, style)
						}
					}
				}
				if len(filled) == 0 {
					t.Fatal("a light fill is drawn")
				}
				for _, style := range filled {
					if style.Fg != readableOn(light) {
						t.Fatalf("fill foreground %#v", style.Fg)
					}
				}
				if readableOn(light) == chat.ThemePalette().Text {
					t.Fatal("the fill text is not the theme text")
				}
			})
		})
		fmt.Fprintf(&output, "minimized partial totals: %s\n", strings.TrimRight(minimized.String(), " \t\n\r"))
	})
	// Hard-won: quota review: unreadable long windows hid usable profiles and short limits did not block lanes.
	for _, symbols := range []core.SymbolSet{core.SymbolSetUnicode, core.SymbolSetAscii} {
		chat.WithSymbols(symbols, func() {
			dashboard, now := quotaFixture(t)
			quotasRetainProfiles(dashboard, func(id string) bool { return id == "kimi" || strings.HasPrefix(id, "codex") })
			var shortFallback wiretypes.QuotaWindow
			editQuota(dashboard, "kimi", func(kimi *wiretypes.ProfileQuota) {
				unknown := kimi.Windows[0]
				unknown.Label = "Week"
				unknown.DurationSeconds = seconds(604800)
				unknown.RemainingPercent = nil
				unknown.Used = nil
				limit := int64(100)
				unknown.Limit = &limit
				kimi.Windows = []wiretypes.QuotaWindow{
					unknown,
					quotasWindow("5H", percent(70), seconds(18000), seconds(int64(now)+7200)),
				}
				shortFallback = kimi.Windows[1]
			})
			for _, codex := range []struct {
				id           string
				week, short  uint8
				resetSeconds int64
			}{{"codex", 80, 0, 7200}, {"codex2", 0, 0, 21600}, {"codex3", 0, 9, 3600}} {
				editQuota(dashboard, codex.id, func(report *wiretypes.ProfileQuota) {
					report.Windows = []wiretypes.QuotaWindow{
						quotasWindow("Week", percent(codex.week), seconds(604800), seconds(int64(now)+10800)),
						quotasWindow("5H", percent(codex.short), seconds(18000), seconds(int64(now)+codex.resetSeconds)),
					}
				})
			}
			editQuota(dashboard, "codex4", func(report *wiretypes.ProfileQuota) {
				unknown := report.Windows[0]
				unknown.RemainingPercent = nil
				unknown.Used = nil
				report.Windows = []wiretypes.QuotaWindow{unknown, shortFallback}
			})
			dashboard.quotaExpanded = quotasAllPoolGroups(dashboard)
			dashboard.setSelectionFor(FocusQuota, 0)
			// A live 5H throttle and a spent Week both read 0%, but only the
			// throttle is red and bold. The active Week uses OpenAI's color.
			laid := quotaLines(dashboard, 130, now, true)
			profileLine := func(name string) chat.Line {
				index := slices.IndexFunc(laid.lines, func(line chat.Line) bool {
					return len(line.Spans) > 0 && strings.TrimSpace(line.Spans[0].Content) == name
				})
				if index < 0 {
					t.Fatalf("no row for %s", name)
				}
				return laid.lines[index]
			}
			balanceStyles := func(name string) []chat.Style {
				var styles []chat.Style
				for _, span := range profileLine(name).Spans {
					if strings.HasSuffix(strings.TrimRight(span.Content, " \t\n\r"), "%") {
						styles = append(styles, span.Style)
					}
				}
				return styles
			}
			bold := func(color chat.Color) chat.Style { return chat.Style{}.Foreground(color).Bold() }
			if styles, want := balanceStyles("codex"), []chat.Style{
				bold(providerAccent(core.QuotaProviderOpenAI{})),
				bold(chat.ThemePalette().Error),
			}; !slices.Equal(styles, want) {
				t.Fatalf("codex styles %#v, want %#v", styles, want)
			}
			if styles, want := balanceStyles("codex2"), []chat.Style{chat.Muted(), bold(chat.ThemePalette().Error)}; !slices.Equal(styles, want) {
				t.Fatalf("codex2 styles %#v, want %#v", styles, want)
			}
			if styles, want := balanceStyles("codex3"), []chat.Style{chat.Muted(), chat.Muted()}; !slices.Equal(styles, want) {
				t.Fatalf("codex3 styles %#v, want %#v", styles, want)
			}
			if line := strings.TrimRight(profileLine("codex3").String(), " \t\n\r"); !strings.HasSuffix(line, "9% 1h") {
				t.Fatalf("codex3 row %q", line)
			}
			captureQuotas(&output, quotasSymbolsName(symbols)+" unreadable week and exhausted overlapping windows", dashboard, now, 132, 34)
		})
	}
	for _, symbols := range []core.SymbolSet{core.SymbolSetUnicode, core.SymbolSetAscii} {
		chat.WithSymbols(symbols, func() {
			chat.WithTheme(core.UiThemeMono, func() {
				dashboard, now := quotaFixture(t)
				quotasRetainProfiles(dashboard, func(id string) bool { return strings.HasPrefix(id, "codex-short-") })
				editQuota(dashboard, "codex-short-spent", func(report *wiretypes.ProfileQuota) {
					report.Windows[0].RemainingPercent = percent(30)
				})
				dashboard.setSelectionFor(FocusQuota, 0)
				captureQuotas(&output, quotasSymbolsName(symbols)+" monochrome 30 vs 100 percent under labels", dashboard, now, 30, 7)
			})
		})
	}
	chat.WithSymbols(core.SymbolSetUnicode, func() {
		chat.WithTheme(core.UiThemeLight, func() {
			dashboard, now := quotaFixture(t)
			editQuota(dashboard, "claude5", func(report *wiretypes.ProfileQuota) {
				reset := report.WeeklyWindow().ResetsAtEpochSeconds
				index := slices.IndexFunc(report.Windows, func(window wiretypes.QuotaWindow) bool { return window.Label == "5H" })
				if index < 0 {
					t.Fatal("claude5's 5H window")
				}
				report.Windows[index].ResetsAtEpochSeconds = reset
				fable := slices.IndexFunc(report.Windows, func(window wiretypes.QuotaWindow) bool {
					return window.ModelScope != nil && *window.ModelScope == "fable"
				})
				if fable < 0 {
					t.Fatal("claude5's Fable window")
				}
				report.Windows[fable].ResetsAtEpochSeconds = seconds(int64(now) - 4)
			})
			editQuota(dashboard, "claude2", func(overdue *wiretypes.ProfileQuota) {
				overdue.RefreshedAtEpochSeconds = now - 3600
				overdue.Windows[0].ResetsAtEpochSeconds = seconds(int64(now) - 4)
			})
			editQuota(dashboard, "claude7", func(report *wiretypes.ProfileQuota) {
				report.Windows[1].ResetsAtEpochSeconds = nil
				report.Windows[1].Resets = text("Nov 24 at 1pm")
			})
			editQuota(dashboard, "claude", func(staggered *wiretypes.ProfileQuota) {
				staggered.Windows[1].RemainingPercent = percent(0)
				staggered.Windows[1].ResetsAtEpochSeconds = seconds(int64(now) + 2*86400)
			})
			dashboard.toggleQuotaPool()
			laid := quotaLines(dashboard, 74, now, true)
			profileLines := func(name string) []string {
				var lines []string
				for _, row := range laid.poolRows {
					if lane, ok := row.Row.(QuotaRowLane); ok && lane.ID == name {
						lines = append(lines, laid.lines[row.Line].String())
					}
				}
				return lines
			}
			staggered := profileLines("claude")
			if len(staggered) != 2 || !strings.Contains(staggered[1], "↳ fable") ||
				!strings.HasSuffix(strings.TrimRight(staggered[1], " \t\n\r"), "0% 2d0h") {
				t.Fatalf("%q", staggered)
			}
			sameReset := profileLines("claude4")
			if len(sameReset) != 1 || !strings.HasSuffix(strings.TrimRight(sameReset[0], " \t\n\r"), "—") {
				t.Fatalf("%q", sameReset)
			}
			captureQuotas(&output, "Light · coincident Week and 5H, overdue Fable, and reset text", dashboard, now, 76, 32)
		})
	})
	// Hard-won: quota review: a Month limit did not block the weekly lane, a stale
	// five-hour reading hid the weekly reset marker, and indexed accents drew
	// filled and spent cells alike.
	for _, symbols := range []core.SymbolSet{core.SymbolSetUnicode, core.SymbolSetAscii} {
		chat.WithSymbols(symbols, func() {
			dashboard, now := quotaFixture(t)
			quotasRetainProfiles(dashboard, func(id string) bool { return id == "kimi" || id == "claude5" })
			editQuota(dashboard, "kimi", func(kimi *wiretypes.ProfileQuota) {
				kimi.Windows[0].RemainingPercent = percent(0)
				kimi.Windows[0].ResetsAtEpochSeconds = seconds(int64(now) + 12*3600)
				week := kimi.Windows[0]
				week.Label = "Week"
				week.RemainingPercent = percent(100)
				week.ResetsAtEpochSeconds = seconds(int64(now) + 2*86400)
				kimi.Windows = append(kimi.Windows, week)
			})
			editQuota(dashboard, "claude5", func(claude *wiretypes.ProfileQuota) {
				claude.RefreshedAtEpochSeconds = now - 3600
				for i := range claude.Windows {
					claude.Windows[i].ResetsAtEpochSeconds = seconds(int64(now) + 4*3600)
					if claude.Windows[i].Label == "5H" {
						claude.Windows[i].ResetsAtEpochSeconds = seconds(int64(now) - 600)
					}
				}
			})
			dashboard.quotaExpanded = quotasAllPoolGroups(dashboard)
			dashboard.setSelectionFor(FocusQuota, 0)
			captureQuotas(&output, quotasSymbolsName(symbols)+" month limit blocks 5H on the Week row; overdue 5H preserves Week", dashboard, now, 100, 20)
		})
	}
	claudeOnly := func(id string) bool {
		return strings.HasPrefix(id, "claude") && id != "claude-aws" && id != "claude-login"
	}
	for _, symbols := range []core.SymbolSet{core.SymbolSetUnicode, core.SymbolSetAscii} {
		chat.WithSymbols(symbols, func() {
			dashboard, now := quotaFixture(t)
			quotasRetainProfiles(dashboard, claudeOnly)
			claude5 := dashboard.quotas["claude5"]
			template := *claude5.FiveHourWindow()
			editQuota(dashboard, "claude2", func(report *wiretypes.ProfileQuota) {
				report.Windows[0].ResetsAtEpochSeconds = seconds(int64(now) + 4*3600)
			})
			for _, shifted := range []struct {
				id    string
				hours int64
			}{{"claude5", 2}, {"claude7", 0}} {
				editQuota(dashboard, shifted.id, func(report *wiretypes.ProfileQuota) {
					five := template
					five.ResetsAtEpochSeconds = seconds(int64(now) + shifted.hours*3600)
					report.Windows = slices.DeleteFunc(report.Windows, func(window wiretypes.QuotaWindow) bool { return window.Label == "5H" })
					report.Windows = append(report.Windows, five)
				})
			}
			dashboard.toggleQuotaPool()
			captureQuotas(&output, quotasSymbolsName(symbols)+" 5H reset at now and banked balance", dashboard, now, 60, 36)
		})
	}
	// Hard-won: quota review: one-cell and omitted segments looked spent at 40%.
	for _, symbols := range []core.SymbolSet{core.SymbolSetUnicode, core.SymbolSetAscii} {
		chat.WithSymbols(symbols, func() {
			dashboard, now := quotaFixture(t)
			quotasRetainProfiles(dashboard, claudeOnly)
			editQuota(dashboard, "claude5", func(report *wiretypes.ProfileQuota) {
				index := slices.IndexFunc(report.Windows, func(window wiretypes.QuotaWindow) bool { return window.Label == "Week" })
				if index < 0 {
					t.Fatal("claude5's Week window")
				}
				report.Windows[index].RemainingPercent = percent(40)
				price := uint32(1)
				report.MonthlyPriceUsd = &price
				banked := uint64(1)
				report.BankedResets = &banked
			})
			for _, size := range [][2]int{{60, 8}, {16, 26}, {11, 44}} {
				captureQuotas(&output, quotasSymbolsName(symbols)+" tiny segment remaining and banked resets", dashboard, now, size[0], size[1])
			}
		})
	}
	// Hard-won: quota review: failed probes vanished from partial totals for other periods.
	chat.WithSymbols(core.SymbolSetUnicode, func() {
		dashboard, now := quotaFixture(t)
		quotasRetainProfiles(dashboard, func(id string) bool { return strings.HasPrefix(id, "codex") || strings.HasPrefix(id, "gemini") })
		for _, id := range []string{"codex2", "gemini2"} {
			editQuota(dashboard, id, func(report *wiretypes.ProfileQuota) {
				report.Error = text("login refused; sign in again")
				report.Windows = nil
			})
		}
		dashboard.setSelectionFor(FocusQuota, 0)
		captureQuotas(&output, "failed probes missing from every eligible period and scope", dashboard, now, 132, 22)
		for _, id := range []string{"codex2", "gemini2"} {
			editQuota(dashboard, id, func(report *wiretypes.ProfileQuota) { report.Error = nil })
		}
		captureQuotas(&output, "empty reports missing from every eligible period and scope", dashboard, now, 132, 22)
	})
	// Muse while no five-hour window is open: Meta reports nothing, so one
	// profile shows the weekly figure carried from its earlier probes and
	// the other, with none to carry, says it is idle.
	chat.WithSymbols(core.SymbolSetUnicode, func() {
		dashboard, now := quotaFixture(t)
		quotasRetainProfiles(dashboard, func(id string) bool { return id == "muse2" || id == "muse3" })
		editQuota(dashboard, "muse2", func(carried *wiretypes.ProfileQuota) {
			carried.Extra = nil
			carried.Windows = []wiretypes.QuotaWindow{
				quotasWindow("Week", percent(78), seconds(604800), seconds(int64(now)+3*86400)),
			}
		})
		editQuota(dashboard, "muse3", func(idle *wiretypes.ProfileQuota) {
			idle.Windows = nil
			idle.Extra = text(wiretypes.IdleLabel)
		})
		dashboard.quotaExpanded = quotasAllPoolGroups(dashboard)
		dashboard.setSelectionFor(FocusQuota, 0)
		captureQuotas(&output, "idle Muse with and without a weekly reading", dashboard, now, 100, 10)
	})
	// A Pro plan reports Gemini 4 Argon as its own pool; a plan that does
	// not keeps its Gemini reading in the same Gemini pool and is not
	// missing from Argon's.
	chat.WithSymbols(core.SymbolSetUnicode, func() {
		dashboard, now := quotaFixture(t)
		quotasRetainProfiles(dashboard, func(id string) bool { return strings.HasPrefix(id, "gemini") })
		editQuota(dashboard, "gemini", func(separate *wiretypes.ProfileQuota) {
			for i := range separate.Windows {
				if pool, ok := wiretypes.AntigravityPoolOfWindow(&separate.Windows[i]); ok && pool == core.AntigravityQuotaPoolGemini {
					separate.Windows[i].ModelScope = text(core.AntigravityQuotaPoolGemini.ReportedScope(true))
				}
			}
			argon := quotasWindow("Week", percent(64), seconds(604800), seconds(int64(now)+6*86400+23*3600))
			argon.ModelScope = text(core.AntigravityQuotaPoolArgon.ReportedScope(true))
			separate.Windows = append(separate.Windows, argon)
		})
		dashboard.quotaExpanded = quotasAllPoolGroups(dashboard)
		dashboard.setSelectionFor(FocusQuota, 0)
		captureQuotas(&output, "Antigravity with and without a separate Argon pool", dashboard, now, 132, 16)
	})
	core.AssertGolden(t, "testdata", "quota-provider-pools", output.String())
}
