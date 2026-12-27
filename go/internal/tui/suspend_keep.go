package tui

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"time"

	uv "github.com/charmbracelet/ultraviolet"

	"github.com/BrokkAi/mjolnir/go/internal/chat"
	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"github.com/BrokkAi/mjolnir/go/internal/wiretypes"
)

// The request pointer identifies one generation, even on reopening the same path.
type DashboardActionListKeep struct {
	Context         context.Context
	SessionID, Path string
	Offset, Limit   uint64
}

func (*DashboardActionListKeep) isDashboardAction() {}

type keepBrowser struct {
	sessionID string
	roots     []core.KeepDir
	levels    []keepLevel // first level selects a root
	pending   *DashboardActionListKeep
	cancel    context.CancelFunc
	// hidden is set by each draw: the terminal is too short for the list.
	hidden bool
}

type keepLevel struct {
	path, title   string
	selected      int
	entries       []wiretypes.ListedEntry
	seen          map[string]bool
	offset, total uint64
	failure       string
}

func (b *keepBrowser) current() *keepLevel { return &b.levels[len(b.levels)-1] }

// start opens the only directory at once. With several it stays on their
// names, because Suspend deletes them all.
func (b *keepBrowser) start() DashboardAction {
	own := slices.IndexFunc(b.roots, func(dir core.KeepDir) bool { return dir.SessionID == b.sessionID })
	b.levels = []keepLevel{{selected: max(own, 0)}}
	if len(b.roots) == 1 {
		return b.open()
	}
	return DashboardActionNone{}
}

func (b *keepBrowser) stop() {
	if b.pending != nil {
		b.cancel()
		b.pending = nil
	}
}

func (b *keepBrowser) up() {
	if len(b.levels) > 1 {
		b.stop()
		b.levels = b.levels[:len(b.levels)-1]
	}
}

// The wire name can lose invalid UTF-8 bytes. A malformed encoded path
// still has a display name, but cannot be opened.
func (l *keepLevel) entryPath(entry wiretypes.ListedEntry) (path, name string, err error) {
	os := core.SshHostOsPosix
	if core.IsAbsoluteIncludingUNCForSSH(core.SshHostOsWindows, l.path) {
		os = core.SshHostOsWindows
	}
	if entry.EncodedPath == "" {
		return core.JoinForSSH(os, l.path, entry.Name), entry.Name, nil
	}
	path, err = core.DecodePath(entry.EncodedPath)
	if err != nil {
		return "", entry.Name, err
	}
	name = entry.Name
	if parts := core.ComponentsForSSH(os, path); len(parts) > 0 {
		name = parts[len(parts)-1]
	}
	return path, name, nil
}

func (b *keepBrowser) open() DashboardAction {
	l := b.current()
	var child keepLevel
	switch {
	case len(b.levels) == 1:
		root := b.roots[l.selected]
		child = keepLevel{path: root.Path, title: core.SanitizeTerminalLine(root.Title)}
	case l.selected < len(l.entries):
		entry := l.entries[l.selected]
		if entry.Kind != wiretypes.ListedKindDirectory {
			return DashboardActionNone{}
		}
		path, name, err := l.entryPath(entry)
		if err != nil {
			l.failure = err.Error()
			return DashboardActionNone{}
		}
		child = keepLevel{path: path, title: l.title + "/" + core.VisiblePath(name)}
	case b.pending == nil && (l.failure != "" || l.offset < l.total):
		return b.load()
	default:
		return DashboardActionNone{}
	}
	b.stop() // Opening a child can interrupt paging in its parent.
	child.seen = make(map[string]bool)
	b.levels = append(b.levels, child)
	return b.load()
}

func (b *keepBrowser) load() DashboardAction {
	l := b.current()
	l.failure = ""
	ctx, cancel := context.WithCancel(context.Background())
	b.cancel = cancel
	b.pending = &DashboardActionListKeep{Context: ctx, SessionID: b.sessionID, Path: l.path, Offset: l.offset, Limit: 30}
	if l.offset > 0 {
		b.pending.Limit = 100
	}
	return b.pending
}

func (d *DashboardState) ApplyKeepListing(request *DashboardActionListKeep, page wiretypes.SessionListing, err error) {
	d.inMode(func(mode Mode) bool {
		dialog, ok := mode.(ModeConfirm)
		if !ok {
			return false
		}
		c, ok := dialog.confirmation.(ConfirmationSuspendSession)
		return ok && c.keep != nil && c.keep.pending == request && c.SessionID == request.SessionID
	}, func() {
		dialog := d.mode.(ModeConfirm)
		dialog.confirmation.(ConfirmationSuspendSession).keep.apply(page, err)
		if err != nil {
			dialog.form.RevealTop()
		}
	})
}

func (b *keepBrowser) apply(page wiretypes.SessionListing, err error) {
	b.stop()
	l := b.current()
	if err != nil {
		l.failure = client.FailureText(err)
		return
	}
	// A changing directory can repeat entries. Advance past every returned
	// slot, including duplicates, so we don't keep asking for the same page.
	l.offset += uint64(len(page.Entries))
	l.total = l.offset
	if page.Total != nil && len(page.Entries) > 0 {
		l.total = *page.Total
	}
	for _, e := range page.Entries {
		// Two names that are not UTF-8 can read the same.
		if key := cmp.Or(e.EncodedPath, core.EncodePath(e.Name)); !l.seen[key] {
			l.seen[key] = true
			l.entries = append(l.entries, e)
		}
	}
	l.selected = min(l.selected, b.rows()-1)
}

func (b *keepBrowser) control() chat.ControlKindChoiceList {
	return chat.ControlKindChoiceList{Len: b.rows(), Selected: b.current().selected, Identity: b.identity()}
}

// identity names the rows: the roots, or the level's entries and the row
// after them that loads, retries, pages on or says the level is empty.
func (b *keepBrowser) identity() chat.ListIdentity {
	if len(b.levels) == 1 {
		return chat.ListKeysOf(b.roots, func(r core.KeepDir) string { return r.Path })
	}
	l := b.current()
	keys := make([]string, 0, len(l.entries)+2)
	keys = append(keys, l.path)
	for _, e := range l.entries {
		keys = append(keys, cmp.Or(e.EncodedPath, core.EncodePath(e.Name)))
	}
	if b.rows() > len(l.entries) {
		// NUL keeps the trailing row apart from any entry's path.
		switch {
		case b.pending != nil:
			keys = append(keys, "\x00loading")
		case l.failure != "":
			keys = append(keys, "\x00retry")
		case len(l.entries) == 0:
			keys = append(keys, "\x00empty")
		default:
			keys = append(keys, "\x00more")
		}
	}
	return chat.ListKeys(keys...)
}

func (b *keepBrowser) rows() int {
	if len(b.levels) == 1 {
		return len(b.roots)
	}
	l := b.current()
	n := len(l.entries)
	if n == 0 || b.pending != nil || l.failure != "" || l.offset < l.total {
		n++
	}
	return n
}

func (b *keepBrowser) row(i, width int) chat.Line {
	l := b.current()
	switch {
	case len(b.levels) == 1:
		return chat.RawLine(truncateToCells(core.SanitizeTerminalLine(b.roots[i].Title), width, TruncateSummary))
	case i < len(l.entries):
		entry := l.entries[i]
		date := "—"
		if entry.Modified != nil {
			if t, err := time.Parse(time.RFC3339, *entry.Modified); err == nil {
				date = t.Local().Format(time.DateOnly)
			}
		}
		suffix, size := "", ""
		switch entry.Kind {
		case wiretypes.ListedKindDirectory:
			suffix = "/"
		case wiretypes.ListedKindFile:
			size = core.FormatBytes(entry.Size)
		case wiretypes.ListedKindSymlink, wiretypes.ListedKindOther:
		}
		const gap, dateWidth, sizeWidth = 2, 10, 12
		nameWidth := max(width-gap-dateWidth-sizeWidth, 1)
		_, base, _ := l.entryPath(entry)
		name := truncateToCells(core.VisiblePath(base), nameWidth-len(suffix), TruncateSummary) + suffix
		return chat.RawLine(tableCell(name, nameWidth, false, TruncatePlain) +
			"  " + tableCell(date, dateWidth, false, TruncatePlain) + tableCell(size, sizeWidth, true, TruncatePlain))
	case b.pending != nil:
		return chat.StyledLine(l10n.T("Loading…"), chat.Muted())
	case l.failure != "":
		return chat.StyledLine(l10n.T("Retry"), dialogsWarningStyle())
	case l.offset < l.total:
		more := l.total - l.offset
		return chat.RawLine(l10n.Count(more, "... and %d more", "... and %d more", more))
	default:
		return chat.StyledLine(l10n.T("Empty directory"), chat.Muted())
	}
}

const keepVisibleRows = 8

// The rows of the confirmation, which scrolls on its own, that the list
// leaves in place.
const keepConfirmationRows = 4

// heading names the list of directories and says how many it holds, because
// only some of them may be in view.
func (b *keepBrowser) heading() string {
	return fmt.Sprintf(".mj/keep/ (%d)", len(b.roots))
}

// text is question with the warning before it and the directories after it,
// for a terminal too short for the list.
func (b *keepBrowser) text(question []chat.Line) []chat.Line {
	lines := append([]chat.Line{keepWarningLine()}, question...)
	lines = append(lines, chat.RawLine(b.heading()))
	for _, dir := range b.roots {
		lines = append(lines, chat.RawLine("  "+core.SanitizeTerminalLine(dir.Title)))
	}
	return append(lines, chat.RawLine(""))
}

func keepWarningLine() chat.Line {
	return chat.StyledLine(l10n.T("Suspend deletes the keep directory without saving its contents."), dialogsWarningStyle())
}

func keepWarning() chat.Paragraph {
	return dialogsParagraph([]chat.Line{keepWarningLine()}).WithWrap(chat.Wrap{Trim: false})
}

// height is the room render uses when it has all it wants: the warning, the
// path, the key hint and the list.
func (b *keepBrowser) height(width int) int {
	warning := keepWarning()
	rows := keepVisibleRows
	if b.current().failure != "" {
		rows = min(rows, b.rows())
	}
	return warning.LineCount(max(width, 1)) + 2 + rows
}

// fits reports whether area holds the warning, the path, the key hint and one
// row of the list below the confirmation.
func (b *keepBrowser) fits(area uv.Rectangle) bool {
	warning := keepWarning()
	return area.Dy() >= keepConfirmationRows+warning.LineCount(max(area.Dx(), 1))+3
}

// split divides an area that fits the browser into the confirmation's rows and
// the browser's below them.
func (b *keepBrowser) split(area uv.Rectangle) (confirmation, browser uv.Rectangle) {
	confirmation, browser = area, area
	browser.Min.Y = area.Max.Y - min(b.height(area.Dx()), area.Dy()-keepConfirmationRows)
	confirmation.Max.Y = browser.Min.Y
	return confirmation, browser
}

// render draws the warning and the list in the browser's part of the dialog.
func (b *keepBrowser) render(frame *chat.Frame, area uv.Rectangle, form *chat.Dialog[DialogControl]) {
	if area.Dy() == 1 {
		b.renderList(frame, area, form)
		return
	}
	warning := keepWarning()
	h := warning.LineCount(max(area.Dx(), 1))
	list := area
	list.Min.Y += h + 2
	frame.RenderWidget(warning, uv.Rect(area.Min.X, area.Min.Y, area.Dx(), h))
	l := b.current()
	path := b.heading()
	if len(b.levels) > 1 {
		path = l.title + "/"
	}
	frame.RenderWidget(chat.RawLine(truncateToCells(path, area.Dx(), TruncateSummary)), uv.Rect(area.Min.X, list.Min.Y-2, area.Dx(), 1))
	frame.RenderWidget(chat.StyledLine(l10n.T("Tab browse · Enter open · ← up"), chat.Muted()), uv.Rect(area.Min.X, list.Min.Y-1, area.Dx(), 1))
	b.renderList(frame, list, form)
}

func (b *keepBrowser) renderList(frame *chat.Frame, list uv.Rectangle, form *chat.Dialog[DialogControl]) {
	l := b.current()
	chat.ChoiceListRenderWindowed(frame, list, b.rows(), l.selected, b.identity(), func(i int) chat.Line { return b.row(i, list.Dx()) }, &form.Form, DialogControlKeep)
	form.SetListActivation(DialogControlKeep, chat.ListActivationSingleClick)
	if l.failure == "" {
		form.SetListKeepsPageKeys(DialogControlKeep)
	}
}
