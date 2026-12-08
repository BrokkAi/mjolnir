//go:build !unix

// Port of mj-cli/src/terminal_background.rs off Unix.

package cli

import (
	uv "github.com/charmbracelet/ultraviolet"

	"github.com/BrokkAi/mjolnir/go/internal/chat"
)

// askTerminalBackground never asks off Unix: the Windows console is read as
// input records, not as the byte stream a reply would arrive on.
func askTerminalBackground(uv.Console) (*chat.Rgb, error) { return nil, nil }
