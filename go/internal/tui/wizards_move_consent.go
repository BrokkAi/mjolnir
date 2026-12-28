package tui

import (
	"maps"
	"slices"
	"strings"

	"github.com/BrokkAi/mjolnir/go/internal/chat"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
)

// moveConsent is what a person agreed to lose in a Move. An answer covers the
// whole session, whatever later preparations find there.
type moveConsent struct {
	// given goes into every preparation. The preparation's fingerprint covers
	// it, so changing it prepares the Move again.
	given core.SuspendConsent
	// found is what the last preparation would lose. It stays on screen while
	// the Move is prepared again. Nil means there is nothing to ask: no
	// preparation yet, or a retry that keeps the consent it was accepted with.
	found *core.SuspendPreflight
	// keep lists the paths we can leave out, including those already skipped.
	keep []moveKeepChoice
	// viewingAll lists every path instead of the first few.
	viewingAll bool
}

type moveKeepChoice struct {
	path string
	skip bool
}

// Negative IDs keep these indexed checkboxes separate from recent projects.
func skipKeepControl(index int) WizardControl { return -1 - WizardControl(index) }

// review takes over what preparation found and the consent it carries.
func (c *moveConsent) review(wizard *ResumeWizard, preparation *core.MovePreparation) {
	previous := c.keep
	c.given, c.found, c.keep = preparation.Selection.Consent, nil, nil
	if wizard.destinationLocked() && preparation.OperationID == wizard.retry.OperationID {
		return
	}
	c.found = preparation.SuspendPreflight
	if c.found == nil {
		c.found = &core.SuspendPreflight{}
	}

	// A retained Move has a fixed file selection.
	if wizard.destinationLocked() {
		return
	}
	// The source reports full target paths. Only descendants of this
	// session's keep directory can be skipped, never the directory itself.
	root, err := core.SnapshotKeepDir("/", &wizard.sessionID)
	if err != nil {
		return
	}
	windowsRoot := core.TextForSSH(core.SshHostOsWindows, root)
	choices := make(map[string]bool)
	for _, blocker := range c.found.Blockers {
		if blocker.Kind != core.SuspendBlockerUncopyableKeepFiles {
			continue
		}
		for _, path := range blocker.Paths {
			_, relative, ok := strings.Cut("/"+path, root+"/")
			if !ok {
				// Windows sources can join a backslash root with either
				// separator. On Unix a backslash belongs to the filename.
				_, tail, found := strings.Cut(path, windowsRoot)
				if found && len(tail) > 0 && (tail[0] == '/' || tail[0] == '\\') {
					relative = strings.ReplaceAll(tail[1:], `\`, "/")
				}
			}
			if relative != "" {
				choices[relative] = false
			}
		}
	}
	// Once excluded, a path disappears from the blockers. Keep it available
	// to undo, in the same Tab order while the other paths remain.
	for _, path := range preparation.Selection.SkipKeepPaths {
		choices[path] = true
	}
	for _, path := range slices.Sorted(maps.Keys(choices)) {
		c.keep = append(c.keep, moveKeepChoice{path, choices[path]})
	}
	// A press on the old list must never release on a different path.
	if !slices.Equal(previous, c.keep) {
		wizard.form.CancelPointer()
	}
}

func (c *moveConsent) skippedPaths() []string {
	var paths []string
	for _, choice := range c.keep {
		if choice.skip {
			paths = append(paths, choice.path)
		}
	}
	return paths
}

func (c *moveConsent) boxes() []delegationCheckbox {
	var boxes []delegationCheckbox
	for i, choice := range c.keep {
		boxes = append(boxes, delegationCheckbox{
			skipKeepControl(i), l10n.F("Skip %s", core.VisiblePath(choice.path)), choice.skip, true,
		})
	}
	return append(boxes, c.questions()...)
}

// questions are the required answers. A given answer stays on screen
// even once nothing is found, because it is still sent.
func (c *moveConsent) questions() []delegationCheckbox {
	if c.found == nil {
		return nil
	}
	var boxes []delegationCheckbox
	if len(c.found.OperationsToAbort()) > 0 || bool(c.given.AbortOperations) {
		boxes = append(boxes, delegationCheckbox{
			WizardControlAbortOperations,
			l10n.T("I understand that Git operations in progress across this session will not be kept."),
			bool(c.given.AbortOperations), true,
		})
	}
	if c.found.UntrackedDiscardCount() > 0 || bool(c.given.DiscardUntracked) {
		boxes = append(boxes, delegationCheckbox{
			WizardControlDiscardUntracked,
			l10n.T("I understand all untracked files, nested repositories and stashes across this session (all repositories and linked worktrees), and any keep files this Move does not carry, including unreadable or newly changed files, will be discarded."),
			bool(c.given.DiscardUntracked), true,
		})
	}
	return boxes
}

// missing reports whether a question is still unanswered.
func (c *moveConsent) missing() bool {
	for _, box := range c.questions() {
		if !box.checked {
			return true
		}
	}
	return false
}

// lossLines are what the question id is about.
func (c *moveConsent) lossLines(id WizardControl) []chat.Line {
	if id == skipKeepControl(0) {
		return []chat.Line{chat.RawLine(l10n.T("Use Tab to select a .mj/keep path and Space to skip or include it."))}
	}
	if id == WizardControlAbortOperations {
		operations := c.found.OperationsToAbort()
		if len(operations) == 0 {
			return nil
		}
		return []chat.Line{abortedOperationsLine(operations)}
	}
	if id != WizardControlDiscardUntracked || c.found.UntrackedDiscardCount() == 0 {
		return nil
	}
	var lines []chat.Line
	if paths := c.found.UntrackedDisplayPaths(); len(paths) > 0 {
		lines = append(lines, chat.StyledLine(
			l10n.Count(len(paths), "%d untracked item will not be kept", "%d untracked items will not be kept", len(paths)),
			dialogsWarningStyle(),
		))
		lines = append(lines, untrackedPathLines(paths, c.viewingAll)...)
	}
	if len(c.found.KeepDirs) > 0 {
		size := core.KeepSizeLabel(c.found.KeepDirBytes, c.found.KeepDirBytesIncomplete, core.FormatBytes, core.FormatBytesDown)
		lines = append(lines, chat.StyledLine(l10n.F("Keep directory contents to discard (%s):", size), dialogsWarningStyle()))
		for _, dir := range c.found.KeepDirs {
			lines = append(lines, chat.RawLine("  "+core.SanitizeTerminalLine(dir.Title)))
		}
	}
	return lines
}

// toggleMoveConsent changes an answer, which prepares the Move again.
func (w *ResumeWizard) toggleMoveConsent(id WizardControl) {
	for i := range w.consent.keep {
		if id == skipKeepControl(i) {
			choice := &w.consent.keep[i]
			choice.skip = !choice.skip
			w.dropMovePreparation()
			return
		}
	}
	for _, box := range w.consent.questions() {
		if box.id != id {
			continue
		}
		if id == WizardControlAbortOperations {
			w.consent.given.AbortOperations = !w.consent.given.AbortOperations
		} else {
			w.consent.given.DiscardUntracked = !w.consent.given.DiscardUntracked
		}
		w.dropMovePreparation()
	}
}

// dropMovePreparation makes the review prepare the Move again.
func (w *ResumeWizard) dropMovePreparation() {
	w.expireMoveHandoff()
	w.preparation = nil
	w.preparing = false
	w.preparationRequestID = nil
	w.preparationError = nil
}
