// Port of mj-core/src/worktree_observation.rs.
//
// Shared Git observation for spawn-time provenance and turn-end work facts.

package core

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"os"
	"os/exec"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/BrokkAi/mjolnir/go/internal/async"
)

// ObserverChildren is the registry of the subprocesses Mjolnir runs for
// itself: the observer's Git reads and the guardian's reviewer. A scan
// holds it for the whole scan and a spawn holds it from before the spawn until
// the new process is recorded, so a scan sees every such process that
// exists, or none that is not yet recorded. The zero value is an empty
// registry (Rust: Default); share it by pointer.
//
// Rust's registry is an async mutex around the set of process IDs, and a
// read that is dropped while it waits for the mutex simply goes away. Lock
// takes a context for the same reason: a read whose requester disconnected
// or timed out stops waiting for a scan to finish.
type ObserverChildren struct {
	once sync.Once
	// gate holds one token while the registry is unlocked.
	gate chan struct{}
	// pids is nil until the first child is recorded.
	pids map[uint32]struct{}
}

func (c *ObserverChildren) init() {
	c.once.Do(func() {
		c.gate = make(chan struct{}, 1)
		c.gate <- struct{}{}
	})
}

// Lock takes the registry, waiting until ctx ends at the longest. The holder
// reads and edits the process IDs through PIDs and ends with Unlock.
func (c *ObserverChildren) Lock(ctx context.Context) error {
	c.init()
	select {
	case <-c.gate:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// Unlock releases a registry taken with Lock.
func (c *ObserverChildren) Unlock() {
	c.init()
	c.gate <- struct{}{}
}

// PIDs is the recorded process IDs. Call it only while holding the registry
// (Lock); the set belongs to the registry and stays valid until Unlock.
func (c *ObserverChildren) PIDs() map[uint32]struct{} {
	if c.pids == nil {
		c.pids = map[uint32]struct{}{}
	}
	return c.pids
}

// Start starts command as a recorded subprocess. Call release once it was
// reaped.
func (c *ObserverChildren) Start(ctx context.Context, command *exec.Cmd) (release func(), err error) {
	if err := c.Lock(ctx); err != nil {
		return nil, err
	}
	defer c.Unlock()
	if err := SpawnChild(command); err != nil {
		return nil, err
	}
	child := &registeredChild{children: c, pid: uint32(command.Process.Pid)}
	c.PIDs()[child.pid] = struct{}{}
	return child.release, nil
}

// registeredChild is one recorded subprocess, removed from
// the registry by release (Rust: Drop) when the read ended or its request
// went away.
type registeredChild struct {
	children *ObserverChildren
	pid      uint32
}

// release removes the child from the registry without waiting for it: the
// registry's lock may be held by a scan, and dropping cannot wait.
func (c *registeredChild) release() {
	go func() {
		// A background context never ends, so the lock is always taken.
		if err := c.children.Lock(context.Background()); err != nil {
			panic(fmt.Sprintf("lock the observer registry: %v", err))
		}
		defer c.children.Unlock()
		delete(c.children.PIDs(), c.pid)
	}()
}

// ReadWorktree reads HEAD, branch and dirty paths together from Git's
// porcelain status.
func ReadWorktree(ctx context.Context, children *ObserverChildren, git, directory string) Observed[WorktreeFacts] {
	status, err := observerRunGit(ctx, children, git, directory, []string{
		"status",
		"--porcelain=v2",
		"-z",
		"--branch",
		// Whatever `status.showUntrackedFiles` says, and with untracked
		// directories expanded to their files: a configured `no` would
		// report a tree with new files as clean.
		"--untracked-files=all",
		// A submodule's configured ignore mode must not hide its local work.
		"--ignore-submodules=none",
	})
	if err != nil {
		return ObservedUnavailable[WorktreeFacts](err.Error())
	}
	return ObservedKnown(parseStatus(fromUTF8Lossy(status), directory))
}

// observerRunGit runs Git as a child the observation owns: in a process group
// of its own, killed and reaped when ctx ends (the requester disconnected, or
// the worker is stopping), so a stalled Git never outlives its question and
// repeated requests cannot pile scans up. While the caller stays connected it
// waits with no deadline and no limit on the output, because neither has a
// source: a `git status` takes as long as the tree needs. The error's text is
// the reason the read is unavailable.
func observerRunGit(ctx context.Context, children *ObserverChildren, git, directory string, args []string) ([]byte, error) {
	command := exec.Command(git, append([]string{"-C", directory}, args...)...)
	// GIT_OPTIONAL_LOCKS=0 keeps this read from taking the index lock a
	// concurrent `git commit` of the agent's would need.
	command.Env = append(os.Environ(), "GIT_OPTIONAL_LOCKS=0", "GIT_TERMINAL_PROMPT=0")
	// Recorded as the child starts, under the registry's lock, which a scan
	// holds for its whole duration: a scan sees a Git read that exists, or the
	// read waits to be recorded. Removed when the read ends, however it ends,
	// including when ctx ends on a disconnect.
	if err := children.Lock(ctx); err != nil {
		return nil, fmt.Errorf("could not run git: %w", err)
	}
	held := true
	release := func() {
		if held {
			held = false
			children.Unlock()
		}
	}
	defer release()
	var registered *registeredChild
	output, err := RunBoundedObserved(ctx, command, math.MaxInt, time.Duration(math.MaxInt64), func(pid int) {
		children.PIDs()[uint32(pid)] = struct{}{}
		registered = &registeredChild{children: children, pid: uint32(pid)}
		release()
	})
	release()
	if registered != nil {
		registered.release()
	}
	if err != nil {
		return nil, fmt.Errorf("could not run git: %w", err)
	}
	if output.Status.Success() {
		return output.Stdout, nil
	}
	detail := ""
	if lines := rustLines(fromUTF8Lossy(output.Stderr)); len(lines) > 0 {
		detail = strings.TrimSpace(lines[0])
	}
	if detail == "" {
		return nil, fmt.Errorf("git failed with %s", exitStatusDisplay(output.Status))
	}
	return nil, errors.New(detail)
}

// parseStatus parses `git status --porcelain=v2 -z --branch`: header records
// beginning "# ", then NUL-separated change records. A rename record is
// followed by one more field, the original path.
func parseStatus(text, directory string) WorktreeFacts {
	var headSha, branch *string
	var changed, modified, untracked uint32
	shown := []ChangedPath{}
	fields := strings.Split(text, "\x00")
	for index := 0; index < len(fields); index++ {
		field := fields[index]
		if header, ok := strings.CutPrefix(field, "# "); ok {
			name, value, ok := strings.Cut(header, " ")
			switch {
			case ok && name == "branch.oid" && value != "(initial)":
				headSha = &value
			case ok && name == "branch.head" && value != "(detached)":
				branch = &value
			}
			continue
		}
		if len(field) < 2 {
			continue
		}
		var status, path string
		switch record, rest := field[:2], field[2:]; record {
		case "? ":
			status, path = "?", rest
		// `1 XY sub mH mI mW hH hI path`, `2 XY ... score path` and
		// `u XY ... path` put the path after the eighth, ninth and tenth
		// space-separated fields; paths may contain spaces.
		case "1 ":
			status, path = changeRecord(rest, 8)
		case "2 ":
			// The original path of a rename is its own field.
			index++
			status, path = changeRecord(rest, 9)
		case "u ":
			status, path = changeRecord(rest, 10)
		default:
			continue
		}
		changed = saturatingAddUint32(changed, 1)
		switch status {
		case "?":
			untracked = saturatingAddUint32(untracked, 1)
		case "M":
			modified = saturatingAddUint32(modified, 1)
		}
		if len(shown) < ShownPaths {
			shown = append(shown, ChangedPath{
				Status: status,
				// Exactly as Git reported it; the rendering sanitizes and cuts.
				Path: path,
			})
		}
	}
	shownCount := uint32(len(shown))
	facts := WorktreeFacts{
		Directory: fromUTF8Lossy([]byte(directory)),
		Branch:    branch,
		Changed:   changed,
		Modified:  modified,
		Untracked: untracked,
		Omitted:   changed - min(changed, shownCount),
		Shown:     shown,
	}
	if headSha != nil {
		head := NewHeadCommit(*headSha)
		facts.Head = &head
	}
	return facts
}

// saturatingAddUint32 is u32::saturating_add.
func saturatingAddUint32(a, b uint32) uint32 {
	if sum := uint64(a) + uint64(b); sum <= math.MaxUint32 {
		return uint32(sum)
	}
	return math.MaxUint32
}

// changeRecord is the status letter and path of a `1`, `2` or `u` record
// whose text after the record type is rest; leading fields precede the path.
func changeRecord(rest string, leading int) (string, string) {
	parts := strings.SplitN(rest, " ", leading)
	xy, path := "..", ""
	if len(parts) > 0 {
		xy = parts[0]
	}
	if len(parts) > 1 {
		path = parts[len(parts)-1]
	}
	// Missing letters read as '.', as Rust's unwrap_or('.') does.
	letters := append([]rune(xy), '.', '.')
	index, tree := letters[0], letters[1]
	letter := tree
	switch {
	case index == 'U' || tree == 'U':
		letter = 'U'
	case index != '.':
		letter = index
	}
	return string(letter), path
}

// SpawnWorktree is the immutable provenance captured on the parent's target
// before submitting spawn.
type SpawnWorktree struct {
	ObservedAtMs int64                     `json:"observed_at_ms"`
	Worktree     Observed[WorktreeFacts]   `json:"worktree"`
	Repository   Observed[RepositoryFacts] `json:"repository"`
}

func (s *SpawnWorktree) UnmarshalJSON(data []byte) error {
	type plain SpawnWorktree
	return SerdeDecodeStruct(data, (*plain)(s), false)
}

// RepositoryFacts is where a checkout's repository lives.
type RepositoryFacts struct {
	TopLevel       string `json:"top_level"`
	LinkedWorktree bool   `json:"linked_worktree"`
}

func (r *RepositoryFacts) UnmarshalJSON(data []byte) error {
	type plain RepositoryFacts
	return SerdeDecodeStruct(data, (*plain)(r), false)
}

// UnavailableSpawnWorktree is SpawnWorktree::unavailable: a capture whose
// parts are all unavailable for reason.
func UnavailableSpawnWorktree(reason string) SpawnWorktree {
	return SpawnWorktree{
		ObservedAtMs: EpochMillis(),
		Worktree:     ObservedUnavailable[WorktreeFacts](reason),
		Repository:   ObservedUnavailable[RepositoryFacts](reason),
	}
}

// CaptureSpawnBlocking is CaptureSpawn for a caller that has no context to
// give: the MCP server. A panic in the capture is reported as an unavailable
// observation, as Rust reports the panic of its scoped capture thread.
func CaptureSpawnBlocking(directory string) (captured SpawnWorktree) {
	defer func() {
		if panicked := async.CapturePanic(recover()); panicked != nil {
			slog.Error("Git capture thread panicked", "panic", panicked.Error(), "stack", panicked.Stack)
			captured = UnavailableSpawnWorktree("Git capture thread panicked")
		}
	}()
	return CaptureSpawn(context.Background(), directory)
}

// CaptureSpawn is spawn's observation. It has a two-second latency budget, as
// spawn must continue even on a stalled filesystem (#1745). Ending ctx or
// running out of budget kills the reads' process groups through the shared
// subprocess helper; no detached scan remains.
func CaptureSpawn(ctx context.Context, directory string) SpawnWorktree {
	return captureSpawnWithGit(ctx, directory, "git", 2*time.Second)
}

func captureSpawnWithGit(ctx context.Context, directory, git string, budget time.Duration) SpawnWorktree {
	children := &ObserverChildren{}
	readContext, stop := context.WithCancel(ctx)
	defer stop()
	done := make(chan SpawnWorktree, 1)
	go func() {
		var (
			reads      sync.WaitGroup
			worktree   Observed[WorktreeFacts]
			repository Observed[RepositoryFacts]
		)
		reads.Go(func() {
			worktree = ReadWorktree(readContext, children, git, directory)
		})
		reads.Go(func() {
			var root, gitDir, common string
			var rootErr, gitDirErr, commonErr error
			var paths sync.WaitGroup
			paths.Go(func() { root, rootErr = readRepositoryPath(readContext, children, git, directory, "--show-toplevel") })
			paths.Go(func() {
				gitDir, gitDirErr = readRepositoryPath(readContext, children, git, directory, "--absolute-git-dir")
			})
			paths.Go(func() {
				common, commonErr = readRepositoryPath(readContext, children, git, directory, "--git-common-dir")
			})
			paths.Wait()
			switch {
			case rootErr != nil:
				repository = ObservedUnavailable[RepositoryFacts](rootErr.Error())
			case gitDirErr != nil:
				repository = ObservedUnavailable[RepositoryFacts](gitDirErr.Error())
			case commonErr != nil:
				repository = ObservedUnavailable[RepositoryFacts](commonErr.Error())
			default:
				repository = ObservedKnown(RepositoryFacts{TopLevel: root, LinkedWorktree: !PathEqual(gitDir, common)})
			}
		})
		reads.Wait()
		done <- SpawnWorktree{ObservedAtMs: EpochMillis(), Worktree: worktree, Repository: repository}
	}()
	timer := time.NewTimer(budget)
	defer timer.Stop()
	select {
	case captured := <-done:
		return captured
	case <-timer.C:
		// Dropping the reads kills and reaps their process groups.
		stop()
		<-done
		return UnavailableSpawnWorktree("spawn-time Git capture timed out")
	}
}

// readRepositoryPath is one complete Git result, not a line: Unix paths may
// contain newlines. Remove only Git's final separator and refuse lossy
// serialization.
func readRepositoryPath(ctx context.Context, children *ObserverChildren, git, directory, option string) (string, error) {
	output, err := observerRunGit(ctx, children, git, directory, []string{"rev-parse", "--path-format=absolute", option})
	if err != nil {
		return "", err
	}
	if len(output) > 0 && output[len(output)-1] == '\n' {
		output = output[:len(output)-1]
	}
	if !utf8.Valid(output) {
		return "", fmt.Errorf("Git repository path from %s is not UTF-8 and cannot be serialized", option)
	}
	return string(output), nil
}
