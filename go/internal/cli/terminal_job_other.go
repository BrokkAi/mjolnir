//go:build !unix

package cli

import uv "github.com/charmbracelet/ultraviolet"

// anotherJobHasTheTerminal is false off Unix, which has no terminal job
// control.
func anotherJobHasTheTerminal(uv.Console) bool { return false }
