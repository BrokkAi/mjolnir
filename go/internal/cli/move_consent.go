package cli

import (
	"errors"
	"strings"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
)

// consentToMove asks about each thing the prepared Move would lose, and
// prepares the Move again with the answers, because the preparation's
// fingerprint covers them. Preparing again can find something else to ask
// about, but each question is asked at most once: an answer covers the whole
// session, whatever later preparations find there. A refusal ends the Move
// before anything is submitted; err is a failed preparation. A nil ask
// means --yes, which skips questions but still requires an inventory.
func consentToMove(
	preparation core.MovePreparation,
	prepare func(core.SuspendConsent) (core.MovePreparation, error),
	ask func(question string) (bool, error),
) (settled core.MovePreparation, refusal error, err error) {
	for {
		// The source can be lost while a person answers.
		if hint, ok := preparation.RecoveryHint(); ok {
			return preparation, errors.New(hint), nil
		}
		if failure := preparation.SuspendPreflightFailure; failure != nil && !preparation.SourceUnavailable {
			return preparation, errors.New(failure.DisplayNotice() + "\n" + l10n.T("Run the command again to check again.")), nil
		}
		if ask == nil {
			return preparation, nil, nil
		}
		found := preparation.SuspendPreflight
		// An in-place Move, for example, captures nothing.
		if found == nil {
			return preparation, nil, nil
		}
		if found.HasBlockers() {
			return preparation, l10n.Errorf("cannot move until these blockers are resolved:\n%s", strings.TrimRight(formatMoveBlockers(found.Blockers), "\n")), nil
		}
		consent := preparation.Selection.Consent
		for _, question := range []struct {
			loses bool
			given *core.DiscardConsent
			text  func(*core.SuspendPreflight) string
		}{
			{len(found.OperationsToAbort()) > 0, &consent.AbortOperations, abortOperationsQuestion},
			{found.UntrackedDiscardCount() > 0, &consent.DiscardUntracked, discardUntrackedQuestion},
		} {
			if !question.loses || bool(*question.given) {
				continue
			}
			yes, err := ask(question.text(found))
			if err != nil {
				return preparation, err, nil
			}
			if !yes {
				return preparation, l10n.Errorf("move cancelled before interruption"), nil
			}
			*question.given = true
		}
		if consent == preparation.Selection.Consent {
			return preparation, nil, nil
		}
		if preparation, err = prepare(consent); err != nil {
			return preparation, nil, err
		}
	}
}

func abortOperationsQuestion(found *core.SuspendPreflight) string {
	operations := found.OperationsToAbort()
	kinds := make([]string, 0, len(operations))
	for _, operation := range operations {
		kinds = append(kinds, core.SanitizeTerminalLine(operation.DisplayName()))
	}
	return l10n.F("In-progress Git operation (%s) will not be kept. Uncommitted changes to tracked files are saved, with conflicts as ordinary edits.", strings.Join(kinds, ", ")) + "\n" +
		// The letters in brackets are the keys the answer is read from.
		l10n.T("Continue without the Git operations in progress across this session? [y/N] ")
}

func discardUntrackedQuestion(found *core.SuspendPreflight) string {
	var out strings.Builder
	if paths := found.UntrackedDisplayPaths(); len(paths) > 0 {
		out.WriteString(l10n.Count(len(paths), "%d untracked item will not be kept", "%d untracked items will not be kept", len(paths)) + "\n")
		for _, path := range paths {
			out.WriteString("  " + core.SanitizeTerminalLine(path) + "\n")
		}
	}
	if len(found.KeepDirs) > 0 {
		size := core.KeepSizeLabel(found.KeepDirBytes, found.KeepDirBytesIncomplete, core.FormatBytes, core.FormatBytesDown)
		out.WriteString(l10n.F("Keep directory contents to discard (%s):", size) + "\n")
		for _, dir := range found.KeepDirs {
			out.WriteString("  " + core.SanitizeTerminalLine(dir.Title) + "\n")
		}
	}
	// The letters in brackets are the keys the answer is read from.
	return out.String() + l10n.T("Discard all untracked files, nested repositories and stashes across this session (all repositories and linked worktrees), and any keep files this Move does not carry, including unreadable or newly changed files? [y/N] ")
}

func writeMoveWarnings(out *strings.Builder, preparation *core.MovePreparation) {
	if preparation.DroppedSettings != "" {
		out.WriteString(core.SanitizeTerminalLine(preparation.DroppedSettings) + "\n")
	}
	if failure := preparation.SuspendPreflightFailure; failure != nil {
		out.WriteString(failure.DisplayNotice() + "\n")
	}
}
