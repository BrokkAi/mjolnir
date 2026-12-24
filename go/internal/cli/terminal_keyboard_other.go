//go:build !unix

// Port of crossterm's supports_keyboard_enhancement off Unix.

package cli

import "context"

// supportsKeyboardEnhancement is false off Unix: crossterm does not ask the
// Windows console, which it reads as input records.
func supportsKeyboardEnhancement(context.Context, *terminalGuard) bool { return false }
