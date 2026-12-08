// Port of mj-controller/src/controller/path_completion.rs.

// One entry point for completing a path on the machine that owns it.
//
// Every path field in every surface asks the same question: given what the
// user typed and the host the path belongs to, what could it become? The
// host mapping, the `~` round trip, and the candidate limit live here so no
// screen has to repeat them.

package controller

import (
	"errors"
	"fmt"
	"strings"

	"github.com/BrokkAi/mjolnir/go/internal/buildcache"
	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// Complete `prefix` on `host`. Call only from background work: it may run
// a command on a remote machine.
func (c *Controller) CompletePath(host core.CompletionHost, prefix string, kind core.CompletionKind, executor core.CommandExecutor) (core.PathCompletion, error) {
	if prefix == "" {
		return core.PathCompletion{}, nil
	}
	var cacheHost buildcache.CacheHost
	switch host := host.(type) {
	case core.CompletionHostLocal:
		cacheHost = buildcache.CacheHost{}
	case core.CompletionHostTarget:
		target, found := c.Config.Targets[host.ID]
		if !found {
			return core.PathCompletion{}, fmt.Errorf("unknown target template %s", core.RustDebugString(host.ID))
		}
		resolved, err := buildcache.CacheHostForPathTarget(target)
		if err != nil {
			return core.PathCompletion{}, err
		}
		cacheHost = resolved
	case core.CompletionHostMachine:
		resolved, err := buildcache.CacheHostForPathMachine(host.Machine)
		if err != nil {
			return core.PathCompletion{}, err
		}
		cacheHost = resolved
	default:
		return core.PathCompletion{}, fmt.Errorf("unknown completion host %T", host)
	}
	// Completion lists directories with a POSIX command, which a Windows
	// host does not run: it offers no candidates, and the path is checked
	// when it is entered.
	if cacheHost.SSH != nil && cacheHost.SSH.Os.IsWindows() {
		return core.PathCompletion{}, nil
	}
	var home *string
	needsHome, err := core.NeedsHome(prefix)
	if err != nil {
		return core.PathCompletion{}, err
	}
	if needsHome {
		resolved, err := cacheHost.Home(executor)
		if err != nil {
			return core.PathCompletion{}, err
		}
		home = &resolved
	}
	lookup, err := core.ExpandHome(prefix, home)
	if err != nil {
		return core.PathCompletion{}, err
	}
	// Completion is a text protocol: a trailing separator requests children.
	if strings.HasSuffix(prefix, "/") && !strings.HasSuffix(lookup, "/") {
		lookup += "/"
	}
	var candidates []string
	if cacheHost.IsLocal() {
		candidates = core.LocalCompletions(lookup, kind)
	} else {
		candidates, err = core.SSHCompletions(cacheHost.SSH, lookup, kind, executor)
		if err != nil {
			return core.PathCompletion{}, err
		}
	}
	folded := make([]string, 0, len(candidates))
	for _, candidate := range candidates {
		value, err := foldHome(candidate, home)
		if err != nil {
			return core.PathCompletion{}, err
		}
		folded = append(folded, value)
	}
	candidates = folded
	// The shared prefix belongs to every match, not to the first
	// `MAX_CANDIDATES` the popup can show. Reading it from the shown ones
	// would push the field into a subset of a large directory: fifty
	// dotfiles at the head of `/tmp` would insert `.` and leave the other
	// sixteen thousand entries unreachable without deleting what the
	// completion itself typed.
	insert := core.CommonInsert(prefix, candidates)
	truncated := len(candidates) > core.MaxCandidates
	if truncated {
		candidates = candidates[:core.MaxCandidates]
	}
	return core.PathCompletion{
		Candidates: candidates,
		Insert:     insert,
		Truncated:  truncated,
	}, nil
}

// Return a candidate in the shape the user typed: a path under a home that
// was expanded for the host goes back to `~/...`.
func foldHome(candidate string, home *string) (string, error) {
	if home == nil {
		return candidate, nil
	}
	suffix, ok := core.PathStripPrefix(candidate, *home)
	if !ok {
		return "", errors.New("Completed path is outside the requested home")
	}
	// `~` is the user's shorthand on any host, so it keeps `/` after it.
	value := core.Join("~", suffix)
	if strings.HasSuffix(candidate, "/") && !strings.HasSuffix(value, "/") {
		value += "/"
	}
	return value, nil
}
