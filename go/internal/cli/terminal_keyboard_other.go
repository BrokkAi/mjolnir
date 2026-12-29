//go:build !unix

package cli

import "context"

// The Windows console reader owns the input records. Skip the Unix probes.
func askTerminalKeyboard(context.Context, *terminalGuard) (keyboardMode, error) {
	return keyboardMode{}, nil
}
