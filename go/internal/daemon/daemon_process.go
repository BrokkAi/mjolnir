// Port of mj-daemon/src/daemon/process.rs.

package daemon

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net/netip"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"time"
	"unicode/utf8"

	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/controller"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/githubrelevance"
	"github.com/BrokkAi/mjolnir/go/internal/githubwatch"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
	"github.com/BrokkAi/mjolnir/go/internal/sessiontypes"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
)

// mirrorBuild is a `(session id, build directory)` pair of the sweep's
// referenced set.
type mirrorBuild = struct {
	V0 string
	V1 string
}

func sweepSessionMirrors(root string, started time.Time, sessions map[string]struct{}, referenced map[struct {
	V0 string
	V1 string
}]struct{}, cancellation context.Context) (bool, error) {
	if cancellation.Err() != nil {
		return false, nil
	}
	rootFinished, err := forEachMirrorEntry(root, func(session os.DirEntry) (bool, error) {
		if cancellation.Err() != nil {
			return false, nil
		}
		if !session.Type().IsDir() {
			return true, nil
		}
		sessionID := session.Name()
		if !utf8.ValidString(sessionID) {
			return true, nil
		}
		sessionPath := filepath.Join(root, sessionID)
		if _, known := sessions[sessionID]; !known {
			modified, err := mirrorEntryModified(session)
			if err != nil {
				return false, err
			}
			if modified.Before(started) {
				removed, err := removeMirrorTree(sessionPath, cancellation)
				if err != nil {
					return false, err
				}
				if !removed {
					return false, nil
				}
			}
			return true, nil
		}
		return forEachMirrorEntry(sessionPath, func(build os.DirEntry) (bool, error) {
			if cancellation.Err() != nil {
				return false, nil
			}
			if !build.Type().IsDir() {
				return true, nil
			}
			buildDir := build.Name()
			if !utf8.ValidString(buildDir) {
				return true, nil
			}
			if buildDir == core.SessionMirrorLiveDir {
				return true, nil
			}
			if _, kept := referenced[struct {
				V0 string
				V1 string
			}{sessionID, buildDir}]; kept {
				return true, nil
			}
			modified, err := mirrorEntryModified(build)
			if err != nil {
				return false, err
			}
			if !modified.Before(started) {
				return true, nil
			}
			return removeMirrorTree(filepath.Join(sessionPath, buildDir), cancellation)
		}, false)
	}, true)
	if err != nil {
		return false, err
	}
	return rootFinished, nil
}

func sweepMirrorArchives(root string, started time.Time, cancellation context.Context) (bool, error) {
	if cancellation.Err() != nil {
		return false, nil
	}
	return forEachMirrorEntry(root, func(entry os.DirEntry) (bool, error) {
		if cancellation.Err() != nil {
			return false, nil
		}
		if !entry.Type().IsDir() {
			return true, nil
		}
		modified, err := mirrorEntryModified(entry)
		if err != nil {
			return false, err
		}
		if !modified.Before(started) {
			return true, nil
		}
		return removeMirrorTree(filepath.Join(root, entry.Name()), cancellation)
	}, true)
}

func removeMirrorTree(path string, cancellation context.Context) (bool, error) {
	if cancellation.Err() != nil {
		return false, nil
	}
	finished, err := forEachMirrorEntry(path, func(entry os.DirEntry) (bool, error) {
		if cancellation.Err() != nil {
			return false, nil
		}
		child := filepath.Join(path, entry.Name())
		if entry.Type().IsDir() {
			return removeMirrorTree(child, cancellation)
		}
		if err := client.RemoveFile(child); err != nil {
			return false, err
		}
		return true, nil
	}, false)
	if err != nil {
		return false, err
	}
	if !finished {
		return false, nil
	}
	if cancellation.Err() != nil {
		return false, nil
	}
	if err := removeDirectory(path); err != nil {
		return false, err
	}
	return true, nil
}

// removeDirectory is Rust's std::fs::remove_dir: rmdir, which never removes a
// file or a link.
func removeDirectory(path string) error {
	if err := syscall.Rmdir(path); err != nil {
		return &fs.PathError{Op: "rmdir", Path: path, Err: err}
	}
	return nil
}

// mirrorEntryBatch is how many directory entries one read returns. A large
// orphan tree is read and removed a batch at a time, so cancellation is
// noticed between entries and the whole listing is never held in memory, as
// Rust's lazy `read_dir` iterator is not.
const mirrorEntryBatch = 256

// forEachMirrorEntry is `for entry in std::fs::read_dir(path)`: visit hands
// back false to stop the walk, which then answers false. A directory that
// does not exist answers true when missingIsDone is set (the sweep roots) and
// is an error otherwise.
func forEachMirrorEntry(path string, visit func(os.DirEntry) (bool, error), missingIsDone bool) (bool, error) {
	directory, err := os.Open(path)
	if err != nil {
		if missingIsDone && errors.Is(err, fs.ErrNotExist) {
			return true, nil
		}
		return false, err
	}
	defer directory.Close() //nolint:errcheck // read-only handle
	for {
		entries, err := directory.ReadDir(mirrorEntryBatch)
		for _, entry := range entries {
			proceed, visitErr := visit(entry)
			if visitErr != nil {
				return false, visitErr
			}
			if !proceed {
				return false, nil
			}
		}
		if errors.Is(err, io.EOF) {
			return true, nil
		}
		if err != nil {
			return false, err
		}
	}
}

// mirrorEntryModified is `entry.metadata()?.modified()?`: the entry's own
// modification time, symlinks not followed.
func mirrorEntryModified(entry os.DirEntry) (time.Time, error) {
	info, err := entry.Info()
	if err != nil {
		return time.Time{}, err
	}
	return info.ModTime(), nil
}

// Rust: `GithubWatchHost::github_watch_snapshot`.
func (r *RuntimeState) GithubWatchSnapshot() githubwatch.GithubWatchSnapshot {
	projection := r.controllerProjection()
	return githubwatch.GithubWatchSnapshot{
		Enabled: projection.Config.GithubEventsEnabled(),
		Config:  projection.Config.Github.Watch,
		State:   projection.State,
	}
}

// Rust: `GithubWatchHost::github_events_enabled`.
func (r *RuntimeState) GithubEventsEnabled() bool {
	return WithConfigOf(r, func(config *core.Config) bool { return config.GithubEventsEnabled() })
}

// Rust: `GithubWatchHost::github_token_for_session`.
func (r *RuntimeState) GithubTokenForSession(ctx context.Context, sessionID string) (*string, error) {
	loaded, err := blockingTask(ctx, "load controller for GitHub watch credentials", controller.ControllerLoad)
	if err != nil {
		return nil, err
	}
	token, found, err := loaded.GithubTokenForSession(ctx, sessionID)
	if err != nil {
		return nil, fmt.Errorf("resolve session GitHub credential: %w", err)
	}
	if !found {
		return nil, nil
	}
	return &token, nil
}

// Rust: `GithubWatchHost::github_token_for_repository`.
func (r *RuntimeState) GithubTokenForRepository(ctx context.Context, owner string, repo string, sessionID string) (*string, error) {
	loaded, err := blockingTask(ctx, "load controller for GitHub watch credentials", controller.ControllerLoad)
	if err != nil {
		return nil, err
	}
	token, found, err := loaded.GithubTokenForRepository(ctx, owner, repo, sessionID)
	if err != nil {
		return nil, fmt.Errorf("resolve GitHub watch credential: %w", err)
	}
	if !found {
		return nil, nil
	}
	return &token, nil
}

type wolfGuardianStage1 struct {
	value *githubrelevance.GuardianClassifier
}

// Rust: `GuardianStage1::classify`.
func (w *wolfGuardianStage1) Classify(ctx context.Context, request *core.GuardianReviewRequest) sessionruntime.GuardianStage1Verdict {
	switch result := w.value.Classify(ctx, request).(type) {
	case githubrelevance.GuardianStage1ResultScored:
		return sessionruntime.GuardianStage1Verdict{
			Kind:       sessionruntime.GuardianStage1VerdictKindScored,
			UnsafeProb: result.UnsafeProb,
			Tokens:     result.Tokens,
			ElapsedMs:  result.ElapsedMs,
		}
	case githubrelevance.GuardianStage1ResultEscalated:
		return sessionruntime.GuardianStage1Verdict{
			Kind:      sessionruntime.GuardianStage1VerdictKindEscalated,
			Escalated: result.Reason,
		}
	case githubrelevance.GuardianStage1ResultOverflow:
		return sessionruntime.GuardianStage1Verdict{
			Kind:   sessionruntime.GuardianStage1VerdictKindOverflow,
			Tokens: result.Tokens,
		}
	case githubrelevance.GuardianStage1ResultUnavailable:
		return sessionruntime.GuardianStage1Verdict{
			Kind:   sessionruntime.GuardianStage1VerdictKindUnavailable,
			Reason: result.Reason,
		}
	}
	panic("guardian classifier answered a verdict of an unknown kind")
}

// PID of the process this daemon must not outlive, if one was requested.
//
// Tests start daemons that no client ever attaches to, so idle exit cannot
// retire them, and a test process that dies without unwinding never runs its
// teardown. Naming an owner makes the daemon responsible for its own lifetime.
func ownerPIDToWatch() (uint32, bool, error) {
	value, ok := core.EnvOverride("DAEMON_OWNER_PID")
	if !ok {
		return 0, false, nil
	}
	pid, ok := parseRustU32(value)
	if !ok {
		return 0, false, fmt.Errorf("MJ_DAEMON_OWNER_PID must be a process id, but it is %s", core.RustDebugString(value))
	}
	if !client.ProcessIsAlive(pid) {
		return 0, false, fmt.Errorf("MJ_DAEMON_OWNER_PID names process %d, which is not running", pid)
	}
	return pid, true, nil
}

// parseRustU32 is `value.trim().parse::<u32>()`: decimal digits with an
// optional leading plus sign.
func parseRustU32(value string) (uint32, bool) {
	digits := strings.TrimPrefix(strings.TrimSpace(value), "+")
	if digits == "" || digits[0] == '-' || digits[0] == '+' {
		return 0, false
	}
	parsed, err := strconv.ParseUint(digits, 10, 32)
	if err != nil {
		return 0, false
	}
	return uint32(parsed), true
}

// Where this daemon runs, from [`mj_core::placement::daemon_container`].
func placement() client.DaemonPlacement {
	name, ok := core.DaemonContainer()
	if !ok {
		return client.DaemonPlacement{Kind: client.DaemonPlacementKindHost}
	}
	var runtime *core.DaemonRuntime
	if value, set := os.LookupEnv(client.DaemonContainerRuntimeEnv); set {
		switch value {
		case "podman":
			podman := core.DaemonRuntimePodman
			runtime = &podman
		case "docker":
			docker := core.DaemonRuntimeDocker
			runtime = &docker
		}
	}
	return client.DaemonPlacement{Kind: client.DaemonPlacementKindContainer, Name: name, Runtime: runtime}
}

// placeholderToken is the token containers/k8s/daemon.yaml ships with, for the
// person deploying it to replace.
const placeholderToken = "replace-with-a-long-random-token"

// controlToken is the token clients of the control port present: the one the
// container's launcher chose, or a random one. It refuses the published
// placeholder, which anyone who can reach the port would know.
func controlToken(overrideToken string) (string, error) {
	if overrideToken == "" {
		return randomHex(32)
	}
	if strings.TrimSpace(overrideToken) == placeholderToken {
		return "", errors.New("MJ_DAEMON_TOKEN is still the placeholder from containers/k8s/daemon.yaml, which is public; " +
			"put a long random token in the mjolnir-daemon Secret, for example the output of `openssl rand -hex 32`, and restart the daemon")
	}
	return overrideToken, nil
}

func apiToken(overrideToken *string) (string, error) {
	if overrideToken != nil && *overrideToken != "" {
		return *overrideToken, nil
	}
	return randomHex(32)
}

// allowsNonLoopback reports whether this daemon may listen on, and accept
// clients from, addresses other than loopback. Only a daemon in a container
// may, because its clients reach it through a published port or a Kubernetes
// Service. A container engine forwards a published port from an address of its
// own (Docker uses the bridge gateway, slirp4netns the container's address),
// and a Service's clients are other pods. The token each request carries, not
// the peer address, keeps everyone else on the container's network out.
func allowsNonLoopback(placement client.DaemonPlacement) bool {
	return placement.Kind == client.DaemonPlacementKindContainer
}

// Parse `MJ_DAEMON_API_LISTEN` and refuse non-loopback plain HTTP outside a
// container daemon whose host port publication binds exclusively to loopback.
func parseAPIListenAddress(overrideValue *string, placementArg *client.DaemonPlacement) (string, error) {
	if overrideValue == nil {
		return netip.AddrPortFrom(netip.AddrFrom4([4]byte{127, 0, 0, 1}), 0).String(), nil
	}
	address, err := netip.ParseAddrPort(*overrideValue)
	if err != nil {
		return "", fmt.Errorf("MJ_DAEMON_API_LISTEN is not an address: %s: %w", core.RustDebugString(*overrideValue), err)
	}
	if !address.Addr().IsLoopback() && !allowsNonLoopback(*placementArg) {
		return "", fmt.Errorf("MJ_DAEMON_API_LISTEN must use a loopback address outside a container daemon: %s", address)
	}
	return address.String(), nil
}

func checkLaunchAdmission(layout *core.DataLayout, launchID *string) error {
	if launchID == nil {
		return nil
	}
	id := *launchID
	live := false
	if core.ValidLaunchID(id) {
		file, err := os.OpenFile(layout.DaemonLaunchLock(id), os.O_RDWR, 0)
		switch {
		case err == nil:
			locked, lockErr := core.TryLockFile(file, false)
			if lockErr != nil {
				_ = file.Close()
				return fmt.Errorf("check daemon launch lock: %w", lockErr)
			}
			if locked {
				releaseErr := core.NewFileLock(file).Release()
				_ = file.Close()
				if releaseErr != nil {
					return releaseErr
				}
			} else {
				_ = file.Close()
				live = true
			}
		case errors.Is(err, fs.ErrNotExist):
		default:
			return fmt.Errorf("open daemon launch lock: %w", err)
		}
	}
	if live {
		return nil
	}
	switch core.DaemonAtFence(core.DaemonFenceLaunchEnded) {
	case core.DaemonDecisionExitSuperseded:
		return core.SupersededDaemonLaunch{}
	default:
		panic("ended launch decision")
	}
}

func updateDaemonLaunchSidecar(sidecar string, launchID *string, logFile *string) error {
	if launchID != nil {
		launch := core.DaemonLaunch{Pid: uint32(os.Getpid()), LaunchID: *launchID, LogFile: logFile}
		body, err := core.SerdeJSON(launch)
		if err != nil {
			return err
		}
		if err := core.AtomicWrite(sidecar, body); err != nil {
			return fmt.Errorf("write daemon launch identity: %w", err)
		}
		return nil
	}
	if err := client.RemoveFile(sidecar); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("remove stale daemon launch identity: %w", err)
	}
	return nil
}

func maintainDaemonLaunchSidecar(sidecar string, launchID *string, logFile *string) {
	if err := updateDaemonLaunchSidecar(sidecar, launchID, logFile); err != nil {
		slog.Warn("could not update daemon launch identity", "error", err, "path", sidecar)
	}
}

// Log a startup phase that took long enough to matter, so a slow start after
// an upgrade records where its time went.
// One line naming how many session relay actors the daemon starts at once and
// what kind of target each reaches, so a slow start can be read against the
// size of its reconnect burst.
func logRelayActorsLaunched(targetsArg []sessiontypes.RelaySessionTarget) {
	byKind := map[string]int{}
	for index := range targetsArg {
		kind := "unknown"
		if plan := targetsArg[index].WorkerRecovery; plan != nil {
			kind = core.LocatorKindName(plan.SourceTarget)
		}
		byKind[kind]++
	}
	// `?by_kind` is the Debug form of a BTreeMap: sorted keys.
	kinds := make([]string, 0, len(byKind))
	for kind := range byKind {
		kinds = append(kinds, kind)
	}
	slices.Sort(kinds)
	entries := make([]string, 0, len(kinds))
	for _, kind := range kinds {
		entries = append(entries, fmt.Sprintf("%s: %d", core.RustDebugString(kind), byKind[kind]))
	}
	slog.Info("daemon startup: session relay actors launched",
		"actors", len(targetsArg),
		"by_target_kind", "{"+strings.Join(entries, ", ")+"}")
}

func logStartupPhase(phase string, started time.Time) {
	took := time.Since(started)
	if took >= epilogueClockLoggedStep {
		slog.Info("daemon startup phase finished", "phase", phase, "duration_ms", took.Milliseconds())
	}
}

// DestroyedWithDataLoss only ever comes from an older build.
func isTombstone(session *core.SessionRecord) bool {
	if session == nil {
		return false
	}
	if session.State != core.SessionStateLost {
		return session.State == core.SessionStateDestroyedWithDataLoss
	}
	if session.HasRecoveryCopy() {
		return false
	}
	// A removed machine name can be reused. Require positive evidence
	// before discarding a remote placement, including after restart.
	return !controller.RecordedPlacementIsRemote(session.Target) || session.FailureKind() == core.SessionFailureTargetMissing
}

// Only leaves are eligible. Removing the last child schedules its parent.
func tombstoneSessionIDs(controllerArg *controller.Controller) []string {
	parents := make(map[string]bool)
	for relation := range controllerArg.State.Subagents.Values() {
		parents[relation.ParentSessionID] = true
	}
	var ids []string
	for session := range controllerArg.State.Sessions.Values() {
		if isTombstone(session) && !parents[session.ID] {
			ids = append(ids, session.ID)
		}
	}
	return ids
}

func reconcileTurnSelections(ctx context.Context, cancellation context.Context) {
	drained, stopWatching := watchDraining(ctx, true)
	defer stopWatching()
	if !waitForStartupRecoveryUnlessStopped(ctx, cancellation, drained) {
		return
	}
	result := func() error {
		sessionAfter := ""
		var commandAfter *string
	sessions:
		for {
			if stoppedForHandoffOrShutdown(cancellation, drained) {
				break
			}
			runtime.Gosched()
			scanSession, scanCommand := sessionAfter, commandAfter
			scanned, err := joinBlocking(ctx, func() (store.LegacyTurnSelectionScan, error) {
				return store.NextLegacyTurnSelectionSession(scanSession, scanCommand)
			})
			if err != nil {
				return err
			}
			var session string
			var frontier int64
			switch found := scanned.(type) {
			case store.LegacyTurnSelectionScanDone:
				return nil
			case store.LegacyTurnSelectionScanContinue:
				sessionAfter = found.SessionAfter
				next := found.CommandAfter
				commandAfter = &next
				continue
			case store.LegacyTurnSelectionScanFound:
				sessionAfter = found.SessionID
				commandAfter = nil
				session, frontier = found.SessionID, found.Frontier
			}
			after := int64(0)
			for {
				if stoppedForHandoffOrShutdown(cancellation, drained) {
					break sessions
				}
				runtime.Gosched()
				id, cursor := session, after
				batch, err := blockingResult(ctx, func() (*int64, error) {
					return store.ReconcileLegacyTurnSelectionsBatch(id, cursor, frontier)
				})
				if err != nil {
					return err
				}
				if batch.Err != nil {
					slog.Warn("could not reconcile turn selections", "session_id", session, "error", batch.Err)
					break
				}
				if batch.Value == nil {
					break
				}
				after = *batch.Value
			}
		}
		return nil
	}()
	if result != nil {
		slog.Warn("could not scan legacy turn selections", "error", result)
	}
}

// blockingResult is `spawn_blocking(work).await`: the join error of a task that
// panicked or was abandoned is the second result, what the work answered the
// first.
func blockingResult[T any](ctx context.Context, work func() (T, error)) (async.Result[T], error) {
	result, joinErr := core.SpawnBlockingIn(ctx, func() async.Result[T] {
		value, err := work()
		return async.Result[T]{Value: value, Err: err}
	}).Join(ctx)
	if joinErr != nil {
		return async.Result[T]{}, joinErr
	}
	return result, nil
}

// stoppedForHandoffOrShutdown is the loops' `select! { biased;
// cancellation.cancelled() => break, drain => break, yield_now() => {} }`
// without its yield: whether either of the two has fired, cancellation first.
func stoppedForHandoffOrShutdown(cancellation context.Context, drained <-chan struct{}) bool {
	if cancellation.Err() != nil {
		return true
	}
	select {
	case <-drained:
		return true
	default:
		return false
	}
}

// waitForStartupRecoveryUnlessStopped is the opening `select! { biased;
// cancellation.cancelled() => return, drain => return,
// wait_for_startup_recovery() => {} }`: whether the scan may begin.
func waitForStartupRecoveryUnlessStopped(ctx context.Context, cancellation context.Context, drained <-chan struct{}) bool {
	if stoppedForHandoffOrShutdown(cancellation, drained) {
		return false
	}
	recoveryCtx, stopRecovery := context.WithCancel(ctx)
	defer stopRecovery()
	recovered := make(chan struct{})
	go func() {
		if core.UpgradeWaitForStartupRecovery(recoveryCtx) == nil {
			close(recovered)
		}
	}()
	select {
	case <-cancellation.Done():
		return false
	case <-drained:
		return false
	case <-recovered:
		return !stoppedForHandoffOrShutdown(cancellation, drained)
	case <-ctx.Done():
		return false
	}
}

// Stop between batches on either handoff or normal shutdown. Every committed
// batch is durable progress, so the next daemon can rediscover any remainder.
func backfillToolDetails(ctx context.Context, cancellation context.Context) {
	drained, stopWatching := watchDraining(ctx, true)
	defer stopWatching()
	if !waitForStartupRecoveryUnlessStopped(ctx, cancellation, drained) {
		return
	}
	var cursor *store.ToolDetailBackfillCursor
	for !stoppedForHandoffOrShutdown(cancellation, drained) {
		runtime.Gosched()
		after := cursor
		page, err := joinBlocking(ctx, func() (*store.ToolDetailBackfillCursor, error) {
			return store.IndexToolDetailsPage(after)
		})
		if err != nil {
			if ctx.Err() != nil || stoppedForHandoffOrShutdown(cancellation, drained) {
				return
			}
			slog.Warn("could not index old tool details, will resume on restart", "error", err)
			break
		}
		cursor = page
		if cursor == nil {
			break
		}
	}
	result := func() error {
		sessionAfter := ""
	sessions:
		for {
			if stoppedForHandoffOrShutdown(cancellation, drained) {
				break
			}
			runtime.Gosched()
			after := sessionAfter
			type next struct {
				sessionID string
				frontier  uint64
				found     bool
			}
			scanned, err := joinBlocking(ctx, func() (next, error) {
				sessionID, frontier, found, err := store.NextToolDetailBackfillSession(after)
				return next{sessionID, frontier, found}, err
			})
			if err != nil {
				return err
			}
			if !scanned.found {
				break
			}
			sessionID, frontier := scanned.sessionID, scanned.frontier
			sessionAfter = sessionID
			var rowAfter *store.ToolDetailCursor
			for {
				if stoppedForHandoffOrShutdown(cancellation, drained) {
					break sessions
				}
				runtime.Gosched()
				id, cursor := sessionID, rowAfter
				batch, err := blockingResult(ctx, func() (*store.ToolDetailCursor, error) {
					return store.BackfillToolDetailsBatch(id, frontier, cursor)
				})
				if err != nil {
					return err
				}
				if batch.Err != nil {
					slog.Warn("could not backfill tool details", "session_id", sessionID, "error", batch.Err)
					break
				}
				if batch.Value == nil {
					break
				}
				rowAfter = batch.Value
			}
		}
		return nil
	}()
	if result != nil {
		slog.Warn("could not scan sessions for tool detail backfill", "error", result)
	}
}

// A service can observe cancellation and finish before the serving loop
// selects its own cancellation branch. The shared token owns that decision;
// selecting a completed task alone does not mean the service failed.
func superviseService(ctx context.Context, task *core.JoinHandle[async.Result[struct{}]], outcome *async.Result[struct{}], cancellation context.Context, service string) error {
	result, joinErr := task.Join(ctx)
	// Preserve errors for the epilogue even during an orderly shutdown, and
	// record the consumed join so cleanup never polls the task a second time.
	switch {
	case joinErr != nil:
		*outcome = async.Result[struct{}]{Err: fmt.Errorf("%s failed: %w", service, joinErr)}
	default:
		*outcome = result
	}
	if cancellation.Err() != nil {
		return nil
	}
	return fmt.Errorf("%s stopped unexpectedly", service)
}

func removeOwnedAPIEndpoint(owned *client.APIEndpointMetadata) error {
	return client.RemoveAPIEndpointIfMatching(func(endpoint *client.APIEndpointMetadata) bool {
		return endpoint.Pid == owned.Pid &&
			endpoint.InstanceID == owned.InstanceID &&
			endpoint.Address == owned.Address &&
			endpoint.Token == owned.Token
	})
}

func removeDaemonMetadata(path string) error {
	err := client.RemoveFile(path)
	if err == nil || errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	return fmt.Errorf("remove %s: %w", path, err)
}

// The epilogue has one owner. Publish an immutable step before doing its
// work so the watchdog can name even a wait that never returns.
type epilogueClock struct {
	began   time.Time
	current atomic.Pointer[shutdownStep]
}

type shutdownStep struct {
	name    string
	started time.Time
}

const epilogueClockLoggedStep time.Duration = 250 * time.Millisecond

func (e *epilogueClock) start(endpoint *client.APIEndpointMetadata) {
	e.began = time.Now()
	e.begin("cancel background services")
	slog.Info("daemon shutdown began")
	time.AfterFunc(shutdownForceExitTimeout, func() { e.forceExit(endpoint) })
}

func (e *epilogueClock) begin(name string) *shutdownStep {
	step := &shutdownStep{name: name, started: time.Now()}
	e.current.Store(step)
	return step
}

// Evaluate begin before the blocking argument to record. Keep the serving
// error or, on a normal stop, the first cleanup failure.
func (step *shutdownStep) record(outcome *async.Result[struct{}], cleanup async.Result[struct{}]) {
	if took := time.Since(step.started); took >= epilogueClockLoggedStep {
		slog.Info("daemon shutdown step finished", "step", step.name, "duration_ms", took.Milliseconds())
	}
	recordDaemonCleanup(outcome, step.name, cleanup)
}

func (e *epilogueClock) finish() {
	e.begin("finish daemon process")
	slog.Info("daemon shutdown finished", "duration_ms", time.Since(e.began).Milliseconds())
}

func recordDaemonCleanup(outcome *async.Result[struct{}], operation string, cleanup async.Result[struct{}]) {
	if cleanup.Err == nil {
		return
	}
	err := fmt.Errorf("%s: %w", operation, cleanup.Err)
	if outcome.Err == nil {
		outcome.Err = err
	} else {
		slog.Warn("daemon cleanup step failed", "error", err)
	}
}

func (e *epilogueClock) forceExit(apiEndpoint *client.APIEndpointMetadata) {
	step := e.current.Load()
	// An immediate os.Exit can discard the asynchronous log queue. Use the
	// direct stderr and log-file path. Even a wedged sink or metadata removal
	// must leave the process before the client's stop deadline.
	time.AfterFunc(shutdownForceExitTimeout, func() { os.Exit(1) })
	client.PanicLog(fmt.Sprintf("daemon shutdown did not finish in time; exiting seconds=%d step=%q step_ms=%d",
		int(shutdownForceExitTimeout/time.Second), step.name, time.Since(step.started).Milliseconds()))
	if err := removeDaemonMetadata(client.MetadataPath()); err != nil {
		slog.Warn("could not remove daemon metadata before the forced exit", "error", err)
	}
	if apiEndpoint != nil {
		if err := removeOwnedAPIEndpoint(apiEndpoint); err != nil {
			slog.Warn("could not remove API metadata before the forced exit", "error", err)
		}
	}
	os.Exit(1)
}

// removedHostRefresh is one observed session's refresh state. A session
// whose observation task panicked is held at the session revision that
// failed, so later refreshes neither re-enqueue it nor repeat the ERROR
// until the session changes or stops being observed.
type removedHostRefresh struct {
	inFlight  bool
	taskID    uint64
	panicked  bool
	updatedAt string
}

type removedHostRefreshes map[string]removedHostRefresh

func enqueueRemovedHosts(state *RuntimeState, tasks *async.JoinSet[string], inflight removedHostRefreshes) {
	inflight.enqueue(state.removedHostObservations(), tasks, func(ctx context.Context, observation removedHostObservation) string {
		state.persistRemovedHost(ctx, observation.id, "Session target was removed from configuration", observation.updatedAt)
		return observation.id
	})
}

func (inflight removedHostRefreshes) enqueue(observations []removedHostObservation, tasks *async.JoinSet[string], work func(context.Context, removedHostObservation) string) {
	observed := make(map[string]struct{}, len(observations))
	for _, observation := range observations {
		observed[observation.id] = struct{}{}
	}
	for id, state := range inflight {
		if !state.inFlight {
			if _, ok := observed[id]; !ok {
				delete(inflight, id)
			}
		}
	}
	for _, observation := range observations {
		state, held := inflight[observation.id]
		if held && (state.inFlight || state.panicked && state.updatedAt == observation.updatedAt) {
			continue
		}
		handle := tasks.Spawn(context.Background(), func(ctx context.Context) string {
			return work(ctx, observation)
		})
		inflight[observation.id] = removedHostRefresh{
			inFlight: true, taskID: handle.ID(), updatedAt: observation.updatedAt,
		}
	}
}

// joined records one finished refresh task, reporting the session it
// observed and whether the task failed.
func (inflight removedHostRefreshes) joined(result async.JoinResult[string]) (string, bool) {
	if result.Err != nil {
		for id, state := range inflight {
			if state.inFlight && state.taskID == result.ID {
				state.inFlight = false
				state.panicked = true
				inflight[id] = state
				return id, true
			}
		}
		return "", true
	}
	delete(inflight, result.Value)
	return result.Value, false
}

// Store compatibility is a mandatory guard, independent of optional profile,
// target and credential preparation. A mismatch owns daemon cancellation.
func spawnStoreCompatibilityWatch(cancellation context.Context) *core.JoinHandle[struct{}] {
	return core.Spawn(func() struct{} {
		interval := time.NewTicker(500 * time.Millisecond)
		defer interval.Stop()
		for {
			select {
			case <-cancellation.Done():
				return struct{}{}
			case <-interval.C:
			}
			check := core.SpawnBlocking(store.CheckReadCompatibility)
			var result error
			var joinErr error
			select {
			case <-cancellation.Done():
				return struct{}{}
			case <-check.Done():
				result, joinErr = check.Join(context.Background())
			}
			var mismatch core.StoreSchemaMismatch
			switch {
			case joinErr != nil:
				slog.Error("daemon store compatibility reader failed", "error", joinErr)
				cancelToken(cancellation)
				return struct{}{}
			case result == nil:
			case errors.As(result, &mismatch):
				slog.Error("daemon store schema diverged underneath the daemon; shutting down", "error", result)
				cancelToken(cancellation)
				return struct{}{}
			default:
				slog.Warn("could not check daemon store compatibility", "error", result)
			}
		}
	})
}

// Start Apple's container service when a configured Apple target makes it
// useful. This runs beside daemon startup so a slow launchd registration or
// first health check cannot hold the daemon's event loop or serving phase.
func spawnAppleContainerStartup(state *RuntimeState, cancellation context.Context, settled context.Context, appleTargetConfigured bool) *core.JoinHandle[struct{}] {
	if runtime.GOOS != "darwin" || !appleTargetConfigured {
		cancelToken(settled)
		return nil
	}
	return core.Spawn(func() struct{} {
		// Every way out of this task, a panic included, settles the start.
		defer cancelToken(settled)
		commandCancelled := new(atomic.Bool)
		executor := core.NewCancellableProcessExecutor(commandCancelled).WithDeadline(90 * time.Second)
		type started struct {
			runtime targets.AppleContainerRuntime
			ran     bool
		}
		startup := core.SpawnBlocking(func() async.Result[started] {
			path, pathSet := os.LookupEnv("PATH")
			if !targets.ProgramOnPath("container", path, pathSet) {
				return async.Result[started]{}
			}
			ensured, err := targets.EnsureAppleContainerRuntime(nil, &executor)
			if err != nil {
				return async.Result[started]{Err: err}
			}
			return async.Result[started]{Value: started{runtime: ensured, ran: true}}
		})
		var result async.Result[started]
		select {
		case <-startup.Done():
			joined, joinErr := startup.Join(context.Background())
			if joinErr != nil {
				result = async.Result[started]{Err: fmt.Errorf("Apple container startup task panicked: %w", joinErr)}
			} else {
				result = joined
			}
		case <-cancellation.Done():
			commandCancelled.Store(true)
			_, _ = startup.Join(context.Background())
			slog.Debug("Apple container startup cancelled with the daemon")
			return struct{}{}
		}
		switch {
		case result.Err == nil && (!result.Value.ran || result.Value.runtime == targets.AppleContainerRuntimeRunning):
		case result.Err == nil:
			state.pushNoticef("", "Started the Apple container runtime.")
		case cancellation.Err() != nil:
			slog.Debug("Apple container startup stopped with the daemon", "error", result.Err)
		case targets.IsMissingCommand(result.Err):
			slog.Debug("Apple container is not installed; skipping runtime startup", "error", result.Err)
		default:
			slog.Warn("could not start the Apple container runtime during daemon startup", "error", result.Err)
			state.pushNoticef("", "Could not start the Apple container runtime: %v. Run `container system start` manually.", result.Err)
		}
		return struct{}{}
	})
}

func refreshRuntimeController(ctx context.Context, state *RuntimeState) {
	if err := state.ReloadController(ctx); err != nil {
		slog.Warn("could not refresh daemon controller state", "error", err)
	}
}
