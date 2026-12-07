// Port of mj-controller/src/controller/path_completion.rs.

// One entry point for completing a path on the machine that owns it.
//
// Every path field in every surface asks the same question: given what the
// user typed and the host the path belongs to, what could it become? The
// host mapping, the `~` round trip, and the candidate limit live here so no
// screen has to repeat them.

package controller

import (
	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// Complete `prefix` on `host`. Call only from background work: it may run
// a command on a remote machine.
func (c *Controller) CompletePath(host core.CompletionHost, prefix string, kind core.CompletionKind, executor core.CommandExecutor) (core.PathCompletion, error) {
	panic("unported: mj-controller/src/controller/path_completion.rs Controller::complete_path")
}

// Return a candidate in the shape the user typed: a path under a home that
// was expanded for the host goes back to `~/...`.
func foldHome(candidate string, home *string) (string, error) {
	panic("unported: mj-controller/src/controller/path_completion.rs fold_home")
}
