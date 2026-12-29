//go:build unix

package cli

import (
	"context"
	"regexp"
	"time"

	"github.com/charmbracelet/x/ansi"
)

// Ask both keyboard questions in one round trip. DA1 ends the wait even
// when the terminal ignores both.
const terminalKeyboardQuery = ansi.RequestKittyKeyboard + ansi.QueryModifyOtherKeys + ansi.RequestPrimaryDeviceAttributes

// terminalKeyboardAnswerTimeout is as long as crossterm waits for the
// answer.
const terminalKeyboardAnswerTimeout = 2 * time.Second

var (
	kittyFlagsReply = regexp.MustCompile(`\x1b\[\?[0-9]+u`)
	// xterm answers with the exact command that restores the previous level.
	// Only change levels 0 and 1. Level 2 already reports modified keys.
	modifyOtherKeysReply = regexp.MustCompile(`\x1b\[>4;[01]m`)
)

// askTerminalKeyboard runs in raw mode before the input reader starts.
func askTerminalKeyboard(ctx context.Context, terminal *terminalGuard) (keyboardMode, error) {
	input, err := consoleInput(terminal.console)
	if err != nil {
		return keyboardMode{}, err
	}
	if err := terminal.write(terminalKeyboardQuery); err != nil {
		return keyboardMode{}, err
	}
	replies, err := readTerminalReplies(ctx, terminal, input, time.Now().Add(terminalKeyboardAnswerTimeout))
	if err != nil {
		return keyboardMode{}, err
	}
	if kittyFlagsReply.Match(replies) {
		return keyboardMode{enable: keyboardEnhancementPush, restore: keyboardEnhancementPop}, nil
	}
	if previous := modifyOtherKeysReply.Find(replies); previous != nil {
		return keyboardMode{enable: ansi.SetModifyOtherKeys2, restore: string(previous)}, nil
	}
	return keyboardMode{}, nil
}
