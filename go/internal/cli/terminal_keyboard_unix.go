//go:build unix

// Port of crossterm's supports_keyboard_enhancement on Unix, which the
// terminal guard asks before it enters.

package cli

import (
	"io"
	"log/slog"
	"time"

	uv "github.com/charmbracelet/ultraviolet"
)

// terminalKeyboardQuery asks for the Kitty keyboard protocol's flags
// (`CSI ? u`) and then for the primary device attributes (DA1). A terminal
// that does not speak the protocol answers only DA1, which every terminal
// answers, in order, so DA1 ends the wait.
const terminalKeyboardQuery = "\x1b[?u\x1b[c"

// terminalKeyboardAnswerTimeout is as long as crossterm waits for the
// answer.
const terminalKeyboardAnswerTimeout = 2 * time.Second

// supportsKeyboardEnhancement is whether the terminal reports its Kitty
// keyboard flags, which is what lets it report keys unambiguously. A terminal
// that does not answer, or answers with an error, does not support it. Call
// in raw mode, before anything else reads the terminal's input.
func supportsKeyboardEnhancement(console uv.Console) bool {
	supported, err := askKeyboardEnhancement(console)
	if err != nil {
		slog.Warn("could not ask the terminal about keyboard enhancement", "error", err)
		return false
	}
	return supported
}

func askKeyboardEnhancement(console uv.Console) (bool, error) {
	input, err := consoleInput(console)
	if err != nil {
		return false, err
	}
	if _, err := io.WriteString(console.Writer(), terminalKeyboardQuery); err != nil { //l10n:ignore control sequence the terminal answers, not text
		return false, err
	}
	replies, err := readTerminalReplies(input, time.Now().Add(terminalKeyboardAnswerTimeout))
	if err != nil {
		return false, err
	}
	return keyboardFlagsReply(replies), nil
}

// keyboardFlagsReply is whether replies hold a Kitty keyboard flags reply,
// `ESC [ ? <digits> u`.
func keyboardFlagsReply(replies []byte) bool {
	search := 0
	for {
		offset := findSequence(replies[search:], []byte("\x1b[?"))
		if offset < 0 {
			return false
		}
		start := search + offset + 3
		digits := 0
		for _, b := range replies[start:] {
			if b < '0' || b > '9' {
				break
			}
			digits++
		}
		if end := start + digits; digits > 0 && end < len(replies) && replies[end] == 'u' {
			return true
		}
		search = start
	}
}
