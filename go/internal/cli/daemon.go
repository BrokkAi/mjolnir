// Port of mj-cli/src/daemon.rs.
//
// Application-owned daemon startup and attachment maintenance.
//
// Rust re-exports `mj_client::daemon::*` and
// `mj_client::executable::process_executable_path` from this module; Go
// callers use package client directly (client.ConnectExisting,
// client.DaemonClient, client.ProtocolVersion, client.DaemonNotRunningOf,
// client.ProcessExecutablePath, ...). Its re-export of
// `mj_daemon::daemon::run_daemon_process` belongs to `mj daemon-run`, which
// the Go build does not have yet.
//
// tokio's clock, tasks and select become context.Context, goroutines and
// select; Rust's `Option<T>` results are a pointer or a (value, bool) pair.
// spawn_blocking work runs inline: every caller is already off any render
// loop.

package cli

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/charmbracelet/x/term"

	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/chat"
	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/controller"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/harnessinstall"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"github.com/BrokkAi/mjolnir/go/internal/pglocal"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/workerstaging"
)

// runWhereDaemonLives forwards machine-owned commands before touching
// client stores or credentials: into the daemon container, or over SSH to
// the daemon's host. It returns false when the command runs here.
func runWhereDaemonLives(ctx context.Context, args []string, interactive bool) (bool, error) {
	interactive = interactive && !slices.Contains(args, "--json")
	placement, err := loadDaemonConfig(ctx)
	if err != nil {
		return false, err
	}
	if placement.Runtime != core.DaemonRuntimeSsh {
		// Lifecycle commands for a host or container daemon run here,
		// through management discovery and the engine. Running them inside
		// the container would start a stopped daemon before reporting on it.
		if len(args) > 0 && args[0] == "daemon" {
			return false, nil
		}
		return execInContainer(ctx, args, interactive)
	}
	if placement.Host == nil {
		return false, l10n.Errorf("[daemon] host is required for SSH placement")
	}
	host := *placement.Host
	if strings.HasPrefix(host, "-") {
		return false, l10n.Errorf("[daemon] host cannot be an SSH option")
	}
	instance, hasInstance := placement.RemoteInstance()
	var instancePointer *string
	if hasInstance {
		instancePointer = &instance
	}
	var discoveryError error
	if slices.Equal(args, []string{"daemon", "status"}) {
		fmt.Println(l10n.F("Daemon host: %s", host))
		if hasInstance {
			fmt.Println(l10n.F("Daemon instance: %s", instance))
		} else {
			fmt.Println(l10n.T("Daemon instance: the remote's own"))
		}
		fmt.Println(l10n.F("Client config: %s", core.ConfigPath()))
		this := client.ThisBuild()
		fmt.Println(l10n.F("Client build: %s", this.Published()))
		endpoint, err := client.Discover(ctx, placement, instancePointer, client.DiscoveryIntentExisting)
		if err != nil {
			discoveryError = err
		} else {
			remote, err := client.BuildIdentityParse(endpoint.BuildVersion)
			if err != nil {
				return false, err
			}
			fmt.Println(l10n.F("Daemon build: %s", remote.Published()))
			fmt.Println(l10n.F("Daemon protocol: %d", endpoint.ProtocolVersion))
			fmt.Println(l10n.F("Client protocol: %d", client.ProtocolVersion))
			fmt.Printf("same_source: %t\n", this.SameSource(remote)) //l10n:ignore a field name that scripts read
		}
	}
	argv := []string{placement.RemoteCommandOrDefault()}
	if hasInstance {
		argv = append(argv, "--instance", instance)
	}
	argv = append(argv, args...)
	var status *os.ProcessState
	stdoutTTY, stderrTTY := term.IsTerminal(os.Stdout.Fd()), term.IsTerminal(os.Stderr.Fd())
	if runtime.GOOS == "windows" && !interactive && (!stdoutTTY || !stderrTTY) {
		status, err = client.RunRemoteForwarded(ctx, placement, host, argv, stdoutTTY, stderrTTY)
		if err != nil {
			return false, l10n.Errorf("run SSH command: %w", err)
		}
	} else {
		status, err = runRemoteInherited(placement, host, argv, interactive)
		if err != nil {
			return false, err
		}
	}
	if status.ExitCode() == 127 {
		fmt.Fprintln(os.Stderr, l10n.F("[daemon] remote_command %s was not found on %s; install mj on that host through its own installation channel",
			core.RustDebugString(placement.RemoteCommandOrDefault()), host))
	}
	if !status.Success() {
		code := status.ExitCode()
		if code < 0 {
			code = 1
		}
		os.Exit(code)
	}
	if discoveryError != nil {
		fmt.Fprintln(os.Stderr, l10n.F("Daemon build unavailable: %s", discoveryError))
	}
	return true, nil
}

func runRemoteInherited(placement core.DaemonConfig, host string, argv []string, interactive bool) (*os.ProcessState, error) {
	var sshArgs []string
	if interactive {
		sshArgs = append(sshArgs, "-t")
	}
	sshArgs = append(sshArgs, placement.SSHArgs...)
	sshArgs = append(sshArgs, host, core.DaemonLoginCommand(argv))
	return core.RunInherited(exec.Command("ssh", sshArgs...))
}

const devRestartStaleDaemonEnv = "MJ_DEV_RESTART_STALE_DAEMON"

// startNoticeDelay is how long a launched daemon may take to publish its
// endpoint before the client says out loud that startup is still running.
// Startup opens the store, applies migrations, pins worker sources and
// reconciles interrupted sessions before it can answer anything, so a busy
// machine or a large instance can pass this point and still be healthy.
const startNoticeDelay = 8 * time.Second

// startTimeout bounds startup. Large stores can take more than a minute to
// rebuild a table during an upgrade; this keeps startup bounded while
// allowing those migrations to finish.
const startTimeout = 300 * time.Second

// startupStepInterval is how often a client looks at what a starting daemon
// says it is doing.
const startupStepInterval = 500 * time.Millisecond

// terminalNoticeSink is where terminal notices go while a surface owns the
// terminal: a splash's receiver, or the dashboard's notices bar.
type terminalNoticeSink struct {
	splashRoute uint64
	splash      *async.Unbounded[string]
	dashboard   *chat.Notices
}

// terminalNotices is the one router of daemon startup notices and the API
// client's wait-notices. Every transition of terminal ownership and every
// write to stderr happens under its lock, so a notice can never be printed
// over a terminal that was claimed between the check and the print.
var terminalNotices struct {
	mu            sync.Mutex
	terminalOwned bool
	sink          *terminalNoticeSink
	buffered      []string
	nextRoute     uint64
	// stderr, when set, collects what would go to standard error (Rust's
	// test-only field).
	stderr *[]string
}

// emitTerminalNotice delivers a notice: to the splash or dashboard that owns
// the terminal, to a buffer while the terminal is owned and neither has
// taken it, and to stderr otherwise.
func emitTerminalNotice(message string) {
	state := &terminalNotices
	state.mu.Lock()
	switch sink := state.sink; {
	case sink != nil && sink.splash != nil:
		if sink.splash.Send(message) == nil {
			state.mu.Unlock()
			return
		}
		if state.terminalOwned {
			slog.Info("terminal notice dropped after splash closed", "notice", message)
			state.mu.Unlock()
			return
		}
		writeNoticeStderr(message)
		state.mu.Unlock()
		return
	case sink != nil:
		// The router's lock stays held across Set, so live delivery stays
		// serialized with routeNoticesToDashboard's backlog drain. chat's
		// Notices only locks its own leaf slot and cannot call back into
		// this package.
		sink.dashboard.Set(message)
		state.mu.Unlock()
		return
	case state.terminalOwned:
		slog.Info("terminal notice buffered", "notice", message)
		state.buffered = append(state.buffered, message)
		state.mu.Unlock()
		return
	}
	writeNoticeStderr(message)
	state.mu.Unlock()
}

// writeNoticeStderr prints a notice; the caller holds terminalNotices.mu.
func writeNoticeStderr(message string) {
	if terminalNotices.stderr != nil {
		*terminalNotices.stderr = append(*terminalNotices.stderr, message)
		return
	}
	fmt.Fprintln(os.Stderr, message)
}

// startupNotice reports startup that is taking a while. A splash on the
// alternate screen shows the message itself, since stderr would scribble
// over its frame.
func startupNotice(message string) {
	slog.Info("daemon startup notice", "notice", message)
	emitTerminalNotice(message)
}

// terminalNoticeOwnership holds notice routing until after the terminal has
// been restored (Rust's TerminalNoticeOwnership; Close is its Drop).
type terminalNoticeOwnership struct{}

// claimTerminalNotices takes ownership of notice routing before the terminal
// is put into raw mode. Claiming twice is a defect.
func claimTerminalNotices() *terminalNoticeOwnership {
	terminalNotices.mu.Lock()
	defer terminalNotices.mu.Unlock()
	if terminalNotices.terminalOwned {
		panic("terminal is already owned")
	}
	terminalNotices.terminalOwned = true
	return &terminalNoticeOwnership{}
}

// Close releases the terminal: notices go to stderr again, and what was
// buffered for a surface that never came is dropped.
func (o *terminalNoticeOwnership) Close() {
	terminalNotices.mu.Lock()
	defer terminalNotices.mu.Unlock()
	terminalNotices.terminalOwned = false
	terminalNotices.sink = nil
	terminalNotices.buffered = nil
}

// routeNoticesToDashboard sends the notices buffered so far, and every later
// one, to the dashboard's notices bar.
func routeNoticesToDashboard(notices chat.Notices) {
	terminalNotices.mu.Lock()
	defer terminalNotices.mu.Unlock()
	// The lock is held across the drain, so a notice emitted meanwhile cannot
	// land ahead of the older buffered ones.
	for _, message := range terminalNotices.buffered {
		notices.Set(message)
	}
	terminalNotices.buffered = nil
	terminalNotices.sink = &terminalNoticeSink{dashboard: &notices}
}

// startupNoticeRoute sends startup notices to the receiver
// openStartupNoticeRoute returns until it is closed (Rust drops it).
type startupNoticeRoute struct{ id uint64 }

// openStartupNoticeRoute is Rust's `StartupNoticeRoute::open`: notices
// buffered before the splash opened go to it first.
func openStartupNoticeRoute() (*startupNoticeRoute, *async.Unbounded[string]) {
	channel := async.NewUnbounded[string]()
	terminalNotices.mu.Lock()
	defer terminalNotices.mu.Unlock()
	terminalNotices.nextRoute++
	id := terminalNotices.nextRoute
	for _, message := range terminalNotices.buffered {
		// The receiver was just created and is still open.
		_ = channel.Send(message)
	}
	terminalNotices.buffered = nil
	terminalNotices.sink = &terminalNoticeSink{splashRoute: id, splash: channel}
	return &startupNoticeRoute{id: id}, channel
}

// Close is Rust's Drop: the route stops taking notices, unless a later
// surface has replaced it.
func (r *startupNoticeRoute) Close() {
	terminalNotices.mu.Lock()
	defer terminalNotices.mu.Unlock()
	if sink := terminalNotices.sink; sink != nil && sink.splash != nil && sink.splashRoute == r.id {
		terminalNotices.sink = nil
	}
}

// startupNoticeInterval is how often a notice repeats: the splash replaces
// its status line every second; other notices remain infrequent.
func startupNoticeInterval() time.Duration {
	terminalNotices.mu.Lock()
	defer terminalNotices.mu.Unlock()
	if sink := terminalNotices.sink; sink != nil && sink.splash != nil {
		return time.Second
	}
	return 30 * time.Second
}

type daemonDialFunc func(context.Context, client.DaemonMetadata) (*client.DaemonClient, error)

func daemonDial(dials []daemonDialFunc) daemonDialFunc {
	if len(dials) > 0 && dials[0] != nil {
		return dials[0]
	}
	return client.DaemonClientConnect
}

// daemonStartGuard is the daemon startup lock held exclusively: the only
// hold under which a client may start, stop or replace the daemon.
type daemonStartGuard struct {
	lock *core.FileLock
}

// sharedStartGuard is the daemon startup lock held shared: enough to use the
// running daemon, never to start or replace one. Any number of clients hold
// it at once, and none of them while a client holds it exclusively.
type sharedStartGuard struct {
	lock *core.FileLock
}

// startLockHeld is proof that the startup lock is held for the duration of
// an operation. Rust ties it to the guard's lifetime; Go cannot, so it is a
// token every holder of the lock passes along.
type startLockHeld struct{}

// heldStartLock is the proof for a guard this process holds.
func heldStartLock(*daemonStartGuard) startLockHeld { return startLockHeld{} }

// startLockAlreadyHeld is the proof for the migration receiver, which owns
// the real lock until its callback returns.
func startLockAlreadyHeld() startLockHeld { return startLockHeld{} }

// release is Rust's Drop of the guard: the lock is given up and its file
// closed.
func (g *daemonStartGuard) release() {
	releaseStartLock(&g.lock)
}

// release is Rust's Drop of the guard.
func (g *sharedStartGuard) release() {
	releaseStartLock(&g.lock)
}

// releaseStartLock unlocks and closes a held start lock once.
func releaseStartLock(lock **core.FileLock) {
	if *lock == nil {
		return
	}
	file := (*lock).File()
	(*lock).Drop()
	*lock = nil
	_ = file.Close()
}

// errDaemonRestartCancelled is how cancelled work ends.
var errDaemonRestartCancelled error = daemonRestartCancelled{}

// daemonRestartCancelled is the cancellation's error. It words itself when it
// is read: the variable above is built before the language is chosen.
type daemonRestartCancelled struct{}

func (daemonRestartCancelled) Error() string { return l10n.T("daemon restart cancelled") }

// runCancellable runs work, which ends with errDaemonRestartCancelled as
// soon as the caller sets cancelled (nil: it never ends that way). The flag
// is polled every client.RetryDelay, as Rust's wrapper polls it.
//
// Rust drops the abandoned future at its next await point. Go ends the
// context work was given and joins the work before returning, so an
// abandoned step can never finish later and hold a lock or a connection
// nobody owns: what it did finish is released.
func runCancellable[T any](ctx context.Context, cancelled *atomic.Bool, work func(ctx context.Context) (T, error)) (T, error) {
	var zero T
	if cancelled == nil {
		return work(ctx)
	}
	if cancelled.Load() {
		return zero, errDaemonRestartCancelled
	}
	type outcome struct {
		value T
		err   error
	}
	running, cancel := context.WithCancel(ctx)
	defer cancel()
	finished := make(chan outcome, 1)
	go func() {
		value, err := work(running)
		finished <- outcome{value, err}
	}()
	poll := time.NewTicker(client.RetryDelay)
	defer poll.Stop()
	for {
		select {
		case result := <-finished:
			return result.value, result.err
		case <-poll.C:
			if !cancelled.Load() {
				continue
			}
			cancel()
			if result := <-finished; result.err == nil {
				dropAbandoned(result.value)
			}
			return zero, errDaemonRestartCancelled
		}
	}
}

// runCancellableStep is runCancellable for work with no result.
func runCancellableStep(ctx context.Context, cancelled *atomic.Bool, work func(ctx context.Context) error) error {
	_, err := runCancellable(ctx, cancelled, func(ctx context.Context) (struct{}, error) {
		return struct{}{}, work(ctx)
	})
	return err
}

// checkCancelled is Rust's `run_cancellable(cancelled, async { Ok(()) })`:
// a point where cancellation takes effect.
func checkCancelled(cancelled *atomic.Bool) error {
	if cancelled != nil && cancelled.Load() {
		return errDaemonRestartCancelled
	}
	return nil
}

// dropAbandoned releases a result nobody took: a connection is closed, a
// held startup lock released.
func dropAbandoned(value any) {
	switch held := value.(type) {
	case existingDaemonUse:
		held.daemon.Close()
	case interface{ Close() }:
		held.Close()
	case interface{ release() }:
		held.release()
	}
}

func acquireStartGuard(ctx context.Context, path string) (*daemonStartGuard, error) {
	lock, err := acquireStartLock(ctx, path, false)
	if err != nil {
		return nil, err
	}
	return &daemonStartGuard{lock: lock}, nil
}

func acquireSharedStartGuard(ctx context.Context, path string, dials ...daemonDialFunc) (*sharedStartGuard, error) {
	lock, err := acquireStartLock(ctx, path, true, dials...)
	if err != nil {
		return nil, err
	}
	return &sharedStartGuard{lock: lock}, nil
}

func acquireStartLock(ctx context.Context, path string, shared bool, dials ...daemonDialFunc) (*core.FileLock, error) {
	query := func(ctx context.Context) []string { return runningDaemonBlockers(ctx, dials...) }
	asked := time.Now()
	prewarmAt := asked.Add(startNoticeDelay - blockerPrewarmLead)
	noticeAt := asked.Add(startNoticeDelay)
	blockers := &pendingBlockers{}
	defer blockers.close()
	for {
		lock, err := tryStartLock(path, shared)
		if err != nil {
			return nil, err
		}
		if lock != nil {
			if waited := time.Since(asked); waited >= loggedPhase {
				slog.Info("waited for the daemon startup lock another client held",
					"waited_ms", waited.Milliseconds(), "shared", shared)
			}
			return lock, nil
		}
		now := time.Now()
		if !now.Before(noticeAt) {
			startupNotice(sharedHandoffNotice(blockers.refresh(ctx, query)))
			noticeAt = now.Add(startupNoticeInterval())
		} else if !now.Before(prewarmAt) {
			blockers.ensureStarted(ctx, query)
		}
		if err := sleepContext(ctx, client.RetryDelay); err != nil {
			return nil, err
		}
	}
}

// tryStartLock is one attempt at the startup lock: the held lock, or nil
// when another client holds it in a mode that excludes this one.
func tryStartLock(path string, shared bool) (*core.FileLock, error) {
	if parent := filepath.Dir(path); parent != path {
		if err := core.CreateOwnerOnlyDirectory(parent); err != nil {
			return nil, err
		}
	}
	file, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, l10n.Errorf("open daemon startup lock: %w", err)
	}
	locked, err := core.TryLockFile(file, shared)
	if err != nil {
		file.Close() //nolint:errcheck // lock file: closing releases the lock; nothing is written
		return nil, l10n.Errorf("lock daemon startup: %w", err)
	}
	if !locked {
		file.Close() //nolint:errcheck // lock file: closing releases the lock; nothing is written
		return nil, nil
	}
	return core.NewFileLock(file), nil
}

// sharedHandoffNotice is the line shown while another client holds the
// startup lock. When that client is replacing the daemon, the running
// daemon names what the handoff is waiting for (blockers, nil when it named
// nothing), so this client can say it too.
func sharedHandoffNotice(blockers []string) string {
	if blockers != nil {
		return l10n.F("Mjolnir is waiting for another client to finish the daemon handoff; the running daemon is finishing: %s.",
			strings.Join(blockers, ", "))
	}
	return l10n.T("Mjolnir is waiting for another client to finish the daemon handoff.")
}

// daemonWasReplaced is whether the daemon identified by instanceID has
// exited or been replaced, as after an automatic upgrade.
func daemonWasReplaced(ctx context.Context, instanceID string) bool {
	daemon, err := client.ConnectExisting(ctx)
	if err != nil {
		return true
	}
	defer daemon.Close()
	identity, err := daemon.Identity(ctx)
	if err != nil {
		return true
	}
	return identity.InstanceID != instanceID
}

// runningDaemonBlockers is what the running daemon, if any, reports as
// holding a handoff open; nil when it reports nothing.
func runningDaemonBlockers(ctx context.Context, dials ...daemonDialFunc) []string {
	metadata, err := client.ReadMetadataAny()
	if err != nil {
		return nil
	}
	return upgradeBlockers(ctx, &metadata, dials...)
}

// loggedPhase: startup phases shorter than this are not logged; longer ones
// always are, so a slow replacement leaves a record of where its time went.
const loggedPhase = 250 * time.Millisecond

// ConnectOrStart connects to this instance's daemon, starting or replacing
// it when needed.
func ConnectOrStart(ctx context.Context) (*client.DaemonClient, error) {
	connector, err := client.DaemonConnectorShared(ctx)
	if err != nil {
		return nil, err
	}
	return connector.ConnectOrStart(ctx, connectOrStartLocal)
}

func connectOrStartLocal(ctx context.Context) (*client.DaemonClient, error) {
	lockPath := core.CurrentDataLayout().DaemonStartLock()
	// Most clients find a daemon they can use. Deciding that needs only a
	// shared hold, so a burst of clients reconnecting after a handoff checks
	// the daemon side by side instead of one at a time, which multiplied
	// each check by the number of clients waiting. A shared hold still waits
	// out a client that holds the lock to start or replace the daemon, so
	// every waiter uses the daemon that client publishes.
	if _, set := os.LookupEnv(devRestartStaleDaemonEnv); !set {
		shared, err := acquireSharedStartGuard(ctx, lockPath)
		if err != nil {
			return nil, err
		}
		existing, err := inspectExistingDaemon(ctx, shared)
		shared.release()
		if err != nil {
			return nil, err
		}
		if use, ok := existing.(existingDaemonUse); ok {
			return use.daemon, nil
		}
	}
	// Starting or replacing the daemon is serialized across clients, and the
	// decision is taken again under the exclusive hold: another client may
	// have published a daemon since the shared check.
	startup, err := acquireStartGuard(ctx, lockPath)
	if err != nil {
		return nil, err
	}
	defer startup.release()
	held := time.Now()
	connected, err := connectOrStartHolding(ctx, startup)
	// Every other client waits while this one holds the lock, so how long
	// it held it is what they waited for.
	if elapsed := time.Since(held); elapsed >= loggedPhase {
		slog.Info("held the daemon startup lock", "held_ms", elapsed.Milliseconds())
	}
	return connected, err
}

// connectOrStartHolding is the body of ConnectOrStart for a caller that
// already holds the daemon startup lock.
//
// That lock is not reentrant within one process, so a caller that needs it
// held across more than one step (a restart holds it across the stop and
// the replacement) must come through here instead of calling ConnectOrStart
// again. The guard is taken only so the requirement is visible at every call
// site.
func connectOrStartHolding(ctx context.Context, startup *daemonStartGuard) (*client.DaemonClient, error) {
	return connectOrStartPrepared(ctx, heldStartLock(startup), &preparedDaemonLaunch{}, nil)
}

// connectOrStartWithHeldStartLock is for the migration receiver, which holds
// this instance's exclusive start lock across publication and this call. The
// lock is owned by the receiver, not this guard.
func connectOrStartWithHeldStartLock(ctx context.Context) (*client.DaemonClient, error) {
	return connectOrStartPrepared(ctx, startLockAlreadyHeld(), &preparedDaemonLaunch{}, nil)
}

func connectOrStartPrepared(ctx context.Context, startup startLockHeld, launch *preparedDaemonLaunch, cancelled *atomic.Bool) (*client.DaemonClient, error) {
	if err := checkCancelled(cancelled); err != nil {
		return nil, err
	}
	if err := maybeReplaceStaleDevelopmentDaemon(ctx, startup, launch, &cancelled); err != nil {
		return nil, err
	}
	prepared, err := prepareExistingDaemon(ctx, startup, launch, &cancelled)
	if err != nil {
		return nil, err
	}
	if prepared.ready != nil {
		return prepared.ready, nil
	}
	priorUnpublished := prepared.priorUnpublished

	// Metadata disappears before shutdown releases the sole-writer lock. Do
	// not launch a child that can only fail to acquire that lock. A
	// container daemon owns a store in its volume, so the host guard is not
	// about it at all.
	if err := runCancellableStep(ctx, cancelled, func(ctx context.Context) error {
		return launch.resolve(ctx, hostDaemonLoginEnvironment)
	}); err != nil {
		return nil, err
	}
	hostLaunch := false
	if launch.placement != nil {
		_, hostLaunch = launch.placement.placement.(configuredPlacementHost)
	}
	if hostLaunch {
		// A fenced store must not get a daemon. The fence is read under the
		// start lock that `mj daemon fence` holds while it writes the row,
		// so a client that waited for the fence sees it here instead of
		// spawning.
		if err := runCancellableStep(ctx, cancelled, func(context.Context) error { return ensureStoreNotFenced() }); err != nil {
			return nil, err
		}
		deadline := time.Now().Add(client.StopTimeout)
		for {
			prepared, err := prepareExistingDaemon(ctx, startup, launch, &cancelled)
			if err != nil {
				return nil, err
			}
			if prepared.ready != nil {
				switch core.LaunchPreflight(core.PreflightObservationReady) {
				case core.PreflightDecisionUseReady:
					return prepared.ready, nil
				default:
					panic("unreachable")
				}
			}
			priorUnpublished = prepared.priorUnpublished
			if err := cleanupLaunchFiles(); err != nil {
				return nil, err
			}
			free, err := runCancellable(ctx, cancelled, func(context.Context) (bool, error) { return fencedStoreIsFree() })
			if err != nil {
				return nil, err
			}
			observation := core.PreflightObservationStoreBusy
			if free {
				observation = core.PreflightObservationStoreFree
			}
			switch core.LaunchPreflight(observation) {
			case core.PreflightDecisionLaunch:
			case core.PreflightDecisionWait:
				if !time.Now().Before(deadline) {
					switch core.LaunchReadiness(core.ReadinessDeadlineExpired) {
					case core.ReadinessDecisionFailed:
						return nil, l10n.Errorf("controller store is still owned by another process after %ds; daemon startup was not attempted",
							int64(client.StopTimeout/time.Second))
					default:
						panic("unreachable")
					}
				}
				if err := runCancellableStep(ctx, cancelled, func(ctx context.Context) error {
					return sleepContext(ctx, client.RetryDelay)
				}); err != nil {
					return nil, err
				}
				continue
			default:
				panic("unreachable")
			}
			break
		}
	}

	// A timed-out launch can still be starting, as with ordinary daemon
	// start; releasing admission fences contenders that have not acquired
	// the store yet.
	if err := checkCancelled(cancelled); err != nil {
		return nil, err
	}
	var admission *launchAdmission
	var admissionID *string
	if hostLaunch {
		admission, err = createLaunchAdmission()
		if err != nil {
			return nil, err
		}
		defer admission.drop()
		admissionID = &admission.id
	}
	logPath := core.CurrentDataLayout().DaemonLog()
	launched, err := launchDaemon(ctx, logPath, priorUnpublished, launch, admissionID)
	if err != nil {
		return nil, err
	}
	launchedAt := time.Now()
	label := launched.label()
	slog.Info("launched the daemon", "daemon", label)
	shown := launched.describe()

	outcome := waitForReadyDaemon(ctx,
		launched.isAlive,
		func(ctx context.Context) (readyLaunch, error) {
			if launched.container != nil {
				daemon, err := connectReadyContainer(ctx, &launched.container.metadata)
				if err != nil {
					return readyLaunch{}, err
				}
				identity, err := requestDaemonIdentity(ctx, daemon)
				if err != nil {
					daemon.Close()
					return readyLaunch{}, err
				}
				return readyLaunch{client: daemon, identity: &identity}, nil
			}
			daemon, err := client.ConnectExisting(ctx)
			if err != nil {
				return readyLaunch{}, err
			}
			if err := pingDaemon(ctx, daemon); err != nil {
				daemon.Close()
				return readyLaunch{}, err
			}
			if err := checkStoreReadiness(ctx); err != nil {
				daemon.Close()
				return readyLaunch{}, err
			}
			return readyLaunch{client: daemon}, nil
		},
		func(waited time.Duration) {
			startupNotice(l10n.F("Mjolnir daemon %s has been starting for %ds; still waiting.", shown, int64(waited/time.Second)))
		},
		client.ReadDaemonStartup,
	)
	if admission != nil {
		if err := admission.clear(); err != nil {
			if outcome.kind == startupOutcomeReady {
				outcome.ready.Close()
			}
			return nil, err
		}
	}
	var reason string
	switch outcome.kind {
	case startupOutcomeReady:
		ready := outcome.ready
		if container := launched.container; container != nil && ready.identity != nil {
			if container.apiAddress != nil && container.apiToken != nil {
				if err := client.WriteAPIEndpoint(&client.APIEndpointMetadata{
					Address:         *container.apiAddress,
					Token:           *container.apiToken,
					Pid:             0,
					InstanceID:      ready.identity.InstanceID,
					ProtocolVersion: container.metadata.ProtocolVersion,
				}); err != nil {
					ready.Close()
					return nil, err
				}
			}
			if err := writeLauncherMetadata(&container.metadata); err != nil {
				ready.Close()
				return nil, err
			}
		}
		slog.Info("the launched daemon is ready", "daemon", label, "ready_ms", time.Since(launchedAt).Milliseconds())
		return ready.client, nil
	// A daemon that fails to initialize explains itself in its log and
	// exits without ever publishing an endpoint. That explanation is the
	// answer; the client's own failure to reach the absent endpoint is not.
	case startupOutcomeExited:
		launched.stopFailedService(ctx)
		// An engine may still finish an interrupted exec. Keep its
		// credentials.
		reason = l10n.F("Mjolnir daemon %s exited before it was ready", shown)
	case startupOutcomeStillStarting:
		reason = startupWaitFailure(shown, outcome.step, outcome.lastError, outcome.probePending)
	}
	outputPath, output := launched.outputSinceLaunch(ctx, logPath)
	return nil, launched.failure(reason, output, outputPath)
}

// readyLaunch is a launched daemon's first ready connection, with the
// identity a container daemon reported on it.
type readyLaunch struct {
	client   *client.DaemonClient
	identity *client.DaemonIdentity
}

// Close drops the connection of a ready answer nobody took.
func (r readyLaunch) Close() {
	if r.client != nil {
		r.client.Close()
	}
}

func startupWaitFailure(label, step string, lastError error, probePending bool) string {
	reason := l10n.F("Mjolnir daemon %s is still starting after %ds", label, int64(startTimeout/time.Second))
	if step != "" {
		reason += ". " + step
	}
	if probePending {
		reason += ". " + l10n.T("A readiness probe is still pending")
	}
	if lastError != nil {
		reason += ". " + l10n.F("Last completed probe failed: %s", lastError)
	}
	return reason
}

// legacyPlacement is the placement of a daemon that predates the `Identity`
// action.
//
// This is the legacy 2.65.0 path: those container daemons shared the host's
// process namespace on Linux, so `/proc/<pid>/environ` named their
// container. A daemon of this protocol answers for itself instead. Keep this
// only while an upgrade can start from 2.65.x, and delete it with the legacy
// launcher.
func legacyPlacement(pid uint32) client.DaemonPlacement {
	if pid == 0 {
		return client.DaemonPlacement{Kind: client.DaemonPlacementKindContainer, Name: "<unknown>"}
	}
	if runtime.GOOS != "linux" {
		return client.DaemonPlacement{Kind: client.DaemonPlacementKindHost}
	}
	environ, err := os.ReadFile(fmt.Sprintf("/proc/%d/environ", pid))
	if err == nil {
		prefix := client.DaemonContainerEnv + "="
		for _, entry := range strings.Split(string(environ), "\x00") {
			if name, ok := strings.CutPrefix(entry, prefix); ok {
				return client.DaemonPlacement{Kind: client.DaemonPlacementKindContainer, Name: core.LossyUTF8([]byte(name))}
			}
		}
	}
	return client.DaemonPlacement{Kind: client.DaemonPlacementKindHost}
}

// daemonPlacement is the placement the daemon reported (nil when it did
// not), unless the record says it cannot be trusted.
func daemonPlacement(metadata *client.DaemonMetadata, reported *client.DaemonPlacement) client.DaemonPlacement {
	if reported != nil {
		if _, inContainer := reported.Container(); metadata.Pid != 0 || inContainer {
			return *reported
		}
	}
	return legacyPlacement(metadata.Pid)
}

// writeLauncherMetadata publishes the host's `daemon.json` for a daemon
// whose own filesystem is a container volume. The body is owner-only and
// replaced atomically, like the daemon's own publication.
func writeLauncherMetadata(metadata *client.DaemonMetadata) error {
	path := client.MetadataPath()
	parent := filepath.Dir(path)
	if parent == path {
		return errors.New("container daemon metadata path has no parent") //l10n:ignore invariant: daemon.json always has a directory
	}
	if err := core.CreateOwnerOnlyDirectory(parent); err != nil {
		return err
	}
	body, err := core.SerdeJSONPretty(metadata)
	if err != nil {
		return err
	}
	if err := core.AtomicWrite(path, body); err != nil {
		return l10n.Errorf("publish daemon metadata %s: %w", path, err)
	}
	return nil
}

// daemonIdentityOrLegacy is what a daemon reports about itself, or the
// legacy answer when an older daemon cannot report at all.
func daemonIdentityOrLegacy(ctx context.Context, metadata *client.DaemonMetadata) client.DaemonIdentity {
	observed, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	daemon, err := client.DaemonClientConnect(observed, *metadata)
	if err == nil {
		identity, err := requestDaemonIdentity(observed, daemon)
		daemon.Close()
		if err == nil {
			identity.Placement = daemonPlacement(metadata, &identity.Placement)
			return identity
		}
	}
	return client.DaemonIdentity{
		InstanceID:   "",
		BuildVersion: metadata.BuildVersion,
		Placement:    legacyPlacement(metadata.Pid),
	}
}

// configuredPlacement is where the configuration puts the daemon on this
// computer: configuredPlacementHost or configuredPlacementContainer.
//
//sumtype:decl
type configuredPlacement interface{ isConfiguredPlacement() }

// configuredPlacementHost is on the host; reason says why when a container
// was asked for.
type configuredPlacementHost struct{ reason *string }

type configuredPlacementContainer struct{ spec *containerSpec }

func (configuredPlacementHost) isConfiguredPlacement()      {}
func (configuredPlacementContainer) isConfiguredPlacement() {}

// configuredPlacementContainerName is the container's name, compared with
// the daemon's reported placement.
func configuredPlacementContainerName(placement configuredPlacement) (string, bool) {
	if container, ok := placement.(configuredPlacementContainer); ok {
		return container.spec.name, true
	}
	return "", false
}

// resolvePlacement resolves `[daemon]` to a placement. Both the launch and
// the decision to keep or replace a running daemon ask this, so they cannot
// disagree about where the daemon belongs.
func resolvePlacement(ctx context.Context, daemon *core.DaemonConfig) (configuredPlacement, error) {
	if _, ok := daemon.Runtime.Engine(); !ok {
		return configuredPlacementHost{}, nil
	}
	placement, err := resolveContainerPlacement(ctx, daemon)
	if err != nil {
		return nil, err
	}
	switch resolved := placement.(type) {
	case containerPlacementContainer:
		return configuredPlacementContainer{spec: resolved.spec}, nil
	case containerPlacementHost:
		reason := resolved.reason
		return configuredPlacementHost{reason: &reason}, nil
	}
	panic("unknown container placement")
}

func loadDaemonConfig(ctx context.Context) (core.DaemonConfig, error) {
	return core.DaemonConfigLoadPlacement(core.ConfigPath())
}

// daemonRunsThisBuild is whether the daemon, as it describes itself, is this
// build (nil: unknown).
//
// The daemon reports the executable file time in its build identity, so a
// host daemon is this build only when that file is this client's. A daemon
// in a container runs the image's own `mj`, which the launch accepted only
// because the image was built from this build's version and revision; its
// file time is the image's, so version and revision decide there.
func daemonRunsThisBuild(identity *client.DaemonIdentity) (*bool, error) {
	daemon, err := client.BuildIdentityParse(identity.BuildVersion)
	if err != nil {
		return nil, l10n.Errorf("parse daemon build version: %w", err)
	}
	this := client.ThisBuild()
	var runs bool
	if _, inContainer := identity.Placement.Container(); inContainer {
		runs = daemon.SameSource(*this)
	} else {
		runs = daemon.Equal(*this)
	}
	return &runs, nil
}

// preparedDaemonLaunch holds the launch prerequisites resolved before a
// healthy daemon is released. The placement is kept too: container image
// probing must not run again after handoff.
type preparedDaemonLaunch struct {
	placement        *preparedPlacement
	loginEnvironment *preparedLoginEnvironment
}

// preparedPlacement is the daemon configuration and where it places the
// daemon.
type preparedPlacement struct {
	daemon    core.DaemonConfig
	placement configuredPlacement
}

// preparedLoginEnvironment is a discovered login environment, found false
// when the client runs outside a session (Rust: the inner Option).
type preparedLoginEnvironment struct {
	environment map[string]string
	found       bool
}

// hostLoginDiscovery discovers the host daemon's login environment, as
// hostDaemonLoginEnvironment does.
type hostLoginDiscovery func() (environment map[string]string, found bool, err error)

// resolve resolves the placement, then, for a host daemon, the login
// environment, each only once.
func (p *preparedDaemonLaunch) resolve(ctx context.Context, discover hostLoginDiscovery) error {
	if p.placement == nil {
		daemon, err := loadDaemonConfig(ctx)
		if err != nil {
			daemon = core.DefaultDaemonConfig()
		}
		placement, err := resolvePlacement(ctx, &daemon)
		if err != nil {
			return err
		}
		p.placement = &preparedPlacement{daemon: daemon, placement: placement}
	}
	if _, host := p.placement.placement.(configuredPlacementHost); host && p.loginEnvironment == nil {
		type discovered struct {
			environment map[string]string
			found       bool
			err         error
		}
		result, joinErr := core.SpawnBlocking(func() discovered {
			environment, found, err := discover()
			return discovered{environment, found, err}
		}).Join(ctx)
		if joinErr != nil {
			return fmt.Errorf("prepare host daemon login environment task failed: %w", joinErr) //l10n:ignore internal failure of a helper goroutine, never a condition a person causes
		}
		if result.err != nil {
			return result.err
		}
		p.loginEnvironment = &preparedLoginEnvironment{environment: result.environment, found: result.found}
	}
	return nil
}

// clientInSession detects both session markers and workers whose children
// cleared them.
func clientInSession() bool {
	_, id := os.LookupEnv("MJ_SESSION_ID")
	_, bashEnv := os.LookupEnv("MJ_SESSION_BASH_ENV")
	return sessionIndicators(id, bashEnv, func() bool {
		_, ok := core.FindWorkerAncestor(uint32(os.Getpid()))
		return ok
	})
}

func sessionIndicators(id, bashEnv bool, worker func() bool) bool {
	return id || bashEnv || worker()
}

// hostDaemonLoginEnvironment restores the account environment beneath a
// session's profile and shell overlay (found false outside a session).
func hostDaemonLoginEnvironment() (environment map[string]string, found bool, err error) {
	_, id := os.LookupEnv("MJ_SESSION_ID")
	_, bashEnv := os.LookupEnv("MJ_SESSION_BASH_ENV")
	_, configDir := os.LookupEnv("MJ_CONFIG_DIR")
	_, dataDir := os.LookupEnv("MJ_DATA_DIR")
	if restoreDaemonLogin(id || bashEnv, configDir || dataDir, clientInSession) {
		environment, err := harnessinstall.Discover()
		if err != nil {
			return nil, false, l10n.Errorf("restore account login environment for the daemon: %w", err)
		}
		return environment, true, nil
	}
	return nil, false, nil
}

// restoreDaemonLogin is whether the daemon gets the account's login
// environment: a session's own markers say so, and otherwise so does being
// in a session unless the client runs in an isolated configuration or data
// directory, whose daemon must not discover the account's real profiles.
func restoreDaemonLogin(markers, isolated bool, inSession func() bool) bool {
	return markers || (!isolated && inSession())
}

func configureHostDaemonEnvironment(command *exec.Cmd, loginEnvironment map[string]string, found bool) error {
	if found {
		environment := make([]string, 0, len(loginEnvironment))
		for name, value := range loginEnvironment {
			switch name {
			// Absence is significant too: a login script must not
			// redirect the instance selected by this client.
			case "MJ_CONFIG_DIR", "MJ_DATA_DIR", "MJ_INSTANCE", "MJ_DAEMON_PPROF_ADDR":
				continue
			}
			if slices.Contains(daemonClientEnvironment, name) {
				continue
			}
			environment = append(environment, name+"="+value)
		}
		slices.Sort(environment)
		command.Env = environment
	} else if command.Env == nil {
		command.Env = os.Environ()
	}
	// Resolve against the client's cwd before the child changes directory.
	// ConfigDir/DataDir own override and named-instance precedence.
	config, err := core.AbsolutePath(core.CurrentConfigLayout().Root())
	if err != nil {
		return err
	}
	data, err := core.AbsolutePath(core.CurrentDataLayout().Root())
	if err != nil {
		return err
	}
	command.Env = setCommandEnv(command.Env, "MJ_CONFIG_DIR", config)
	command.Env = setCommandEnv(command.Env, "MJ_DATA_DIR", data)
	for _, name := range daemonClientEnvironment {
		if value, ok := os.LookupEnv(name); ok {
			if name == store.DatabaseURLFileVariable && value != "" {
				if value, err = core.AbsolutePath(value); err != nil {
					return err
				}
			}
			command.Env = setCommandEnv(command.Env, name, value)
		} else {
			command.Env = removeCommandEnv(command.Env, name)
		}
	}

	if instance, ok := os.LookupEnv("MJ_INSTANCE"); ok {
		command.Env = setCommandEnv(command.Env, "MJ_INSTANCE", instance)
	}
	if address, ok := os.LookupEnv("MJ_DAEMON_PPROF_ADDR"); ok && address != "" {
		command.Env = setCommandEnv(command.Env, "MJ_DAEMON_PPROF_ADDR", address)
	} else {
		command.Env = removeCommandEnv(command.Env, "MJ_DAEMON_PPROF_ADDR")
	}
	command.Dir = data
	return nil
}

// setCommandEnv is Command::env on an explicit environment list: name is
// set to value, replacing an earlier setting.
func setCommandEnv(environment []string, name, value string) []string {
	return append(removeCommandEnv(environment, name), name+"="+value)
}

// removeCommandEnv is Command::env_remove on an explicit environment list.
func removeCommandEnv(environment []string, name string) []string {
	kept := environment[:0:0]
	for _, entry := range environment {
		if key, _, _ := strings.Cut(entry, "="); key == name {
			continue
		}
		kept = append(kept, entry)
	}
	return kept
}

// launchDaemon starts `mj daemon-run` where `[daemon] runtime` says: a
// detached process on this computer, or a process in this instance's daemon
// container. Either way the caller follows the launched process until the
// daemon answers.
func launchDaemon(ctx context.Context, logPath string, priorUnpublished *client.ContainerDaemonRecord, prepared *preparedDaemonLaunch, launchIDArg *string) (*launchedDaemon, error) {
	retireLegacyNode()
	// An unreadable file is the daemon's to report: it refuses to start and
	// says why, which is the answer this launch then shows.
	if err := prepared.resolve(ctx, hostDaemonLoginEnvironment); err != nil {
		return nil, err
	}
	if prepared.placement == nil {
		panic("launch placement prepared")
	}
	daemon, placement := prepared.placement.daemon, prepared.placement.placement
	prepared.placement = nil
	switch resolved := placement.(type) {
	case configuredPlacementHost:
		if resolved.reason != nil {
			engine, ok := daemon.Runtime.Engine()
			if !ok {
				engine = l10n.T("a container")
			}
			startupNotice(l10n.F("Settings run the Mjolnir daemon in %s, but %s. It runs on this computer instead.", engine, *resolved.reason))
		}
	case configuredPlacementContainer:
		launched, err := launchContainerDaemon(ctx, resolved.spec, priorUnpublished)
		if err != nil {
			return nil, err
		}
		slog.Info("launched the daemon in its container",
			"container", launched.containerName, "port", launched.metadata.Address.Port())
		return &launchedDaemon{pid: 0, logOffset: 0, container: launched, serviceUnit: nil}, nil
	}
	if priorUnpublished != nil {
		if err := clearContainerOwner(priorUnpublished); err != nil {
			return nil, err
		}
	}
	if launchIDArg == nil {
		return nil, errors.New("host launch has no admission lock") //l10n:ignore invariant: a host launch always has its admission
	}
	launchID := *launchIDArg
	if prepared.loginEnvironment == nil {
		panic("host environment prepared")
	}
	login := *prepared.loginEnvironment
	startedAt := time.Now().UTC()
	priorDaemonLogs := client.ExistingDaemonLogNames(filepath.Dir(logPath))
	// Everything the daemon writes from here on belongs to this launch.
	var logOffset uint64
	if info, err := os.Stat(logPath); err == nil {
		logOffset = uint64(info.Size())
	}
	var service, scope *daemonScope
	if runtime.GOOS == "linux" {
		inSession := clientInSession()
		if inSession {
			service = daemonScopeLauncher(login.environment, login.found)
		}
		service = scopeWithLiveManager(login.environment, login.found, service)
		if inSession {
			scope = service
		} else {
			scope = scopeWithLiveManager(login.environment, login.found, daemonScopeLauncher(login.environment, login.found))
		}
	}
	var oomSupport systemdOomSupport
	if runtime.GOOS == "linux" && scope != nil {
		oomSupport = probeSystemdOomSupport(scope.systemdRun, serviceEnvironment(login.environment, login.found, scope.runtimeDir))
	}
	command, err := hostDaemonCommandWithScope(maps.Clone(login.environment), login.found, scope, oomSupport, &launchID)
	if err != nil {
		return nil, err
	}
	stripLauncherEnvironment(command)
	launched := func(pid uint32, serviceUnit *daemonServiceUnit, servicePIDUnknown bool) *launchedDaemon {
		return &launchedDaemon{
			pid:               pid,
			logOffset:         logOffset,
			serviceUnit:       serviceUnit,
			servicePIDUnknown: servicePIDUnknown,
			startedAt:         &startedAt,
			priorDaemonLogs:   priorDaemonLogs,
			launchID:          &launchID,
		}
	}
	if service != nil {
		waiterLock := core.CurrentDataLayout().DaemonLaunchWaiterLock(launchID)
		outcome, err := launchWaiterService(command, login.environment, login.found, service.systemdRun, service.runtimeDir, logPath, oomSupport.service, &waiterLock)
		if err != nil {
			return nil, err
		}
		var observation core.ServiceOutcome
		switch outcome.(type) {
		case waiterServiceAccepted:
			observation = core.ServiceOutcomeAccepted
		case waiterServiceUnknown:
			observation = core.ServiceOutcomeUnknown
		case waiterServiceRejected:
			observation = core.ServiceOutcomeRejected
		}
		switch core.LaunchAfterService(observation) {
		case core.LaunchDecisionWaitForService:
			switch outcome := outcome.(type) {
			case waiterServiceAccepted:
				var known uint32
				if outcome.pid != nil {
					known = *outcome.pid
				}
				return launched(known, &daemonServiceUnit{unit: outcome.unit, runtimeDir: service.runtimeDir, environment: outcome.environment}, outcome.pid == nil), nil
			case waiterServiceUnknown:
				return launched(0, &daemonServiceUnit{unit: outcome.unit, runtimeDir: service.runtimeDir, environment: outcome.environment}, true), nil
			case waiterServiceRejected:
				panic("rejected service has no unit")
			}
			panic(fmt.Sprintf("unclassified waiter service outcome %T", outcome))
		case core.LaunchDecisionStartDetached:
			if rejected, ok := outcome.(waiterServiceRejected); ok {
				slog.Debug("using detached launch after rejection", "reason", rejected.reason)
			}
			fallbackScope := daemonScopeLauncher(login.environment, login.found)
			fallback, err := buildDetachedFallbackCommand(maps.Clone(login.environment), login.found, fallbackScope, launchID)
			if err != nil {
				return nil, err
			}
			fallbackPID, err := core.SpawnDetached(fallback, logPath)
			if err != nil {
				return nil, err
			}
			return launched(fallbackPID, nil, false), nil
		}
	}
	pid, err := core.SpawnDetached(command, logPath)
	if err != nil {
		return nil, err
	}
	return launched(pid, nil, false), nil
}

// buildDetachedFallbackCommand is the waiter command for a detached launch
// after the waiter service was rejected. The user manager is asked again:
// it may have come up or gone away since the service launch.
func buildDetachedFallbackCommand(loginEnvironment map[string]string, found bool, scope *daemonScope, launchID string) (*exec.Cmd, error) {
	scope = scopeWithLiveManager(loginEnvironment, found, scope)
	var oomSupport systemdOomSupport
	if scope != nil {
		oomSupport = probeSystemdOomSupport(scope.systemdRun, serviceEnvironment(loginEnvironment, found, scope.runtimeDir))
	}
	command, err := hostDaemonCommandWithScope(loginEnvironment, found, scope, oomSupport, &launchID)
	if err != nil {
		return nil, err
	}
	stripLauncherEnvironment(command)
	return command, nil
}

// daemonLauncherEnvironment belongs to the invoking client or a container
// launcher, not the persistent host daemon, which chooses its own endpoint
// and token.
var daemonLauncherEnvironment = []string{
	devRestartStaleDaemonEnv,
	"MJ_UPGRADE_RESUME_FILE",
	client.DaemonContainerEnv,
	"MJ_DAEMON_LISTEN",
	"MJ_DAEMON_TOKEN",
}

// daemonSessionEnvironment is the session markers and launch directives a
// host daemon must not inherit, even from a restored login environment.
var daemonSessionEnvironment = []string{
	"MJ_SESSION_ID",
	"MJ_SESSION_BASH_ENV",
	core.SessionNitroMbxEnv,
	core.SessionGitConfigIncludePath,
	core.SessionManagedSubagentEnv,
	core.SessionRawLaunchRecordEnv,
	core.SessionMessageMCPEnv,
	core.SessionProjectToolsRoots,
}

func stripLauncherEnvironment(command *exec.Cmd) {
	for _, name := range daemonLauncherEnvironment {
		command.Env = removeCommandEnv(command.Env, name)
	}
}

// daemonScope is the systemd-run and runtime directory that start the
// daemon in its own user scope.
type daemonScope struct {
	systemdRun string
	runtimeDir string
}

// systemdOomSupport is which daemon units may carry OOMPolicy=continue: the
// waiter service and the daemon scope. Both stay false off Linux.
type systemdOomSupport struct {
	scope   bool
	service bool
}

func hostDaemonCommandWithScope(loginEnvironment map[string]string, found bool, scope *daemonScope, oomSupport systemdOomSupport, launchID *string) (*exec.Cmd, error) {
	executable, err := daemonLaunchExecutable()
	if err != nil {
		return nil, err
	}
	exitDir, err := core.AbsolutePath(core.CurrentDataLayout().DaemonExitsDir())
	if err != nil {
		return nil, err
	}
	args := []string{"daemon-wait-exit", "--exit-dir", exitDir}
	if launchID != nil {
		args = append(args, "--launch-id", *launchID)
	}
	args = append(args, "--")

	command := exec.Command(executable)
	if err := configureHostDaemonEnvironment(command, loginEnvironment, found); err != nil {
		return nil, err
	}
	for _, name := range daemonSessionEnvironment {
		command.Env = removeCommandEnv(command.Env, name)
	}

	if runtime.GOOS == "linux" && scope != nil {
		// Keep the waiter outside the scope so it can record a scope-level
		// kill. Resolve PATH before the launcher changes into the daemon
		// data directory.
		instance, ok := core.InstanceName()
		if !ok {
			instance = "default"
		}
		launcher, err := core.AbsolutePath(scope.systemdRun)
		if err != nil {
			return nil, err
		}
		args = append(args, launcher, "--user", "--scope", "--quiet", "--collect",
			"--description=Mjolnir daemon ("+instance+")")
		if oomSupport.scope {
			args = append(args, "-p", "OOMPolicy=continue")
		}
		args = append(args, "--", "/proc/self/exe", "daemon-run")
		command.Env = setCommandEnv(command.Env, "XDG_RUNTIME_DIR", scope.runtimeDir)
		command.Env = setCommandEnv(command.Env, "DBUS_SESSION_BUS_ADDRESS", "unix:path="+scope.runtimeDir+"/bus")
	} else {
		args = append(args, executable, "daemon-run")
	}
	command.Args = append([]string{executable}, args...)
	if runtime.GOOS != "windows" {
		command.Args[0] = "mj"
	}
	return command, nil
}

// daemonScopeLauncher (Linux only) is the systemd-run and runtime directory
// that start the daemon in its own user scope, or nil when the daemon stays
// in this client's cgroup.
func daemonScopeLauncher(loginEnvironment map[string]string, found bool) *daemonScope {
	if runtime.GOOS != "linux" {
		return nil
	}
	uid := syscall.Geteuid()
	user, err := harnessinstall.AccountName()
	if err != nil {
		return nil
	}
	return daemonScopeLauncherAt(loginEnvironment, found, uint32(uid), user, "/var/lib/systemd/linger")
}

func daemonScopeLauncherAt(loginEnvironment map[string]string, found bool, uid uint32, user string, lingerDir string) *daemonScope {
	// Check the environment systemd-run will receive, including when a
	// session client restores the account's login environment.
	variable := func(name string) (string, bool) {
		if found {
			value, ok := loginEnvironment[name]
			return value, ok
		}
		return os.LookupEnv(name)
	}
	// A restored login environment can omit the runtime directory PAM
	// assigns.
	runtimeDir, present := variable("XDG_RUNTIME_DIR")
	if !present {
		runtimeDir = fmt.Sprintf("/run/user/%d", uid)
	}
	if !pathExists(filepath.Join(runtimeDir, "systemd", "private")) {
		return nil
	}
	// Use a separate unit even inside the user manager: the caller's unit can
	// stop independently, taking an inherited daemon and its workers with it.
	path, pathOK := variable("PATH")
	systemdRun, foundRun := harnessinstall.FindExecutableOnPath("systemd-run", path, pathOK)
	if !foundRun {
		return nil
	}
	// logind stops the user manager at logout without lingering. Keep the
	// detached daemon and its bare workers in their original cgroup then.
	// logind C-escapes account names for linger filenames. Check names that
	// appear verbatim there so an escaped filename cannot match another
	// user.
	for index := 0; index < len(user); index++ {
		b := user[index]
		if b < ' ' || b > '~' || b == '/' || b == '\\' || b == '\'' || b == '"' {
			return nil
		}
	}
	if info, err := os.Stat(filepath.Join(lingerDir, user)); err != nil || !info.Mode().IsRegular() {
		return nil
	}
	return &daemonScope{systemdRun: systemdRun, runtimeDir: runtimeDir}
}

// scopeWithLiveManager keeps scope only while its user manager answers.
func scopeWithLiveManager(loginEnvironment map[string]string, found bool, scope *daemonScope) *daemonScope {
	if scope == nil {
		return nil
	}
	if err := probeUserManager(serviceEnvironment(loginEnvironment, found, scope.runtimeDir)); err != nil {
		slog.Warn("user manager is unreachable; launching the daemon detached", "error", err)
		return nil
	}
	return scope
}

// daemonTelemetryEnvironment is what the client forwards to the daemon it
// launches, in every launch mode, for the daemon's telemetry decision: the
// opt-outs, and a development build's destination.
var daemonTelemetryEnvironment = []string{"DO_NOT_TRACK", "CI", "MJ_TELEMETRY_DSN"}

// daemonClientEnvironment is what only the client decides for the daemon it
// launches on this host. A login environment never supplies any of it: the
// two would otherwise look for the sessions in different databases. A
// daemon in a container has its own.
var daemonClientEnvironment = slices.Concat(daemonTelemetryEnvironment, store.DatabaseVariables)

// serviceEnvironment is the environment systemd tools run with: the login
// environment, or this process's, with the user manager's runtime directory
// and bus.
func serviceEnvironment(loginEnvironment map[string]string, found bool, runtimeDir string) map[string]string {
	environment := map[string]string{}
	if found {
		maps.Copy(environment, loginEnvironment)
		delete(environment, "MJ_DAEMON_PPROF_ADDR")
		for _, name := range daemonClientEnvironment {
			delete(environment, name)
		}
	} else {
		for _, entry := range os.Environ() {
			if name, value, ok := strings.Cut(entry, "="); ok {
				environment[name] = value
			}
		}
		if environment["MJ_DAEMON_PPROF_ADDR"] == "" {
			delete(environment, "MJ_DAEMON_PPROF_ADDR")
		}
	}
	environment["XDG_RUNTIME_DIR"] = runtimeDir
	environment["DBUS_SESSION_BUS_ADDRESS"] = "unix:path=" + runtimeDir + "/bus"
	return environment
}

// serviceControlEnvironment is what controlling a launched service needs.
func serviceControlEnvironment(environment map[string]string) map[string]string {
	// Only the bus address and account lookup context are needed after
	// launch. Do not retain unrelated login credentials in the launch state.
	control := map[string]string{}
	for _, name := range []string{"PATH", "HOME", "USER", "LOGNAME", "XDG_RUNTIME_DIR", "DBUS_SESSION_BUS_ADDRESS"} {
		if value, ok := environment[name]; ok {
			control[name] = value
		}
	}
	return control
}

// systemdStartTimeout: `systemd-run` waits for the transient unit's start
// job, so a slow user manager can hold the client here. A launch that
// exceeds this bound is ambiguous, not failed: systemd may still have
// accepted the unit (Rust's SYSTEMD_START_TIMEOUT).
const systemdStartTimeout = 10 * time.Second

// systemdQueryTimeout: service queries and the manager probe answer quickly
// or not at all. They must not wait forever on a hung user bus (Rust's
// SYSTEMD_QUERY_TIMEOUT).
const systemdQueryTimeout = 2 * time.Second

// probeUserManager checks that the user manager answers on its bus.
func probeUserManager(environment map[string]string) error {
	return probeUserManagerWithTimeout(environment, systemdQueryTimeout)
}

func probeUserManagerWithTimeout(environment map[string]string, timeout time.Duration) error {
	output, err := runSystemdCommand(userSystemctl(environment, "--user", "show-environment"), timeout, "systemd command")
	switch {
	case err != nil:
		return fmt.Errorf("start user manager probe: %w", err) //l10n:ignore only logged: the probe result goes to the log
	case output.Status == nil:
		// Bound only the live bus probe; daemon startup has its own
		// readiness wait.
		return errors.New("user manager probe timed out") //l10n:ignore only logged: the probe result goes to the log
	case !output.Status.Success():
		return fmt.Errorf("user manager probe exited %s", client.ExitStatusDisplay(output.Status)) //l10n:ignore only logged: the probe result goes to the log
	}
	return nil
}

// probeSystemdOomSupport is Rust's systemd_oom_support (renamed because the
// type has the same Go name): the live user manager's and systemd-run's
// versions decide which units may carry OOMPolicy=continue. A failed probe
// keeps startup going without the policy.
func probeSystemdOomSupport(systemdRun string, environment map[string]string) systemdOomSupport {
	detect := func() (systemdOomSupport, error) {
		manager := userSystemctl(environment, "--user", "show", "--property=Version", "--value")
		runClient := exec.Command(systemdRun, "--version")
		names := slices.Sorted(maps.Keys(environment))
		runClient.Env = make([]string, 0, len(names))
		for _, name := range names {
			runClient.Env = append(runClient.Env, name+"="+environment[name])
		}
		managerVersion, err := systemdVersion(manager, false)
		if err != nil {
			return systemdOomSupport{}, fmt.Errorf("read user manager version: %w", err) //l10n:ignore only logged
		}
		clientVersion, err := systemdVersion(runClient, true)
		if err != nil {
			return systemdOomSupport{}, fmt.Errorf("read systemd-run version: %w", err) //l10n:ignore only logged
		}
		version := min(managerVersion, clientVersion)
		return systemdOomSupport{
			// OOMPolicy was added to services in v243 and scopes in v253.
			service: version >= 243,
			scope:   version >= 253,
		}, nil
	}
	support, err := detect()
	if err != nil {
		slog.Warn("cannot determine systemd versions; daemon units omit OOMPolicy=continue", "error", err.Error())
		return systemdOomSupport{}
	}
	return support
}

// systemdVersion is the leading number of a systemd version query's output;
// client output starts with "systemd ".
func systemdVersion(command *exec.Cmd, isClient bool) (uint32, error) {
	output, err := runSystemdCommand(command, systemdQueryTimeout, "systemd command")
	if err != nil {
		return 0, err
	}
	if output.Status == nil {
		return 0, errors.New("systemd version query timed out") //l10n:ignore only logged
	}
	if !output.Status.Success() {
		return 0, fmt.Errorf("systemd version query exited %s", client.ExitStatusDisplay(output.Status)) //l10n:ignore only logged
	}
	if !utf8.Valid(output.Stdout) {
		return 0, errors.New("systemd version is not UTF-8") //l10n:ignore only logged
	}
	text := string(output.Stdout)
	if isClient {
		stripped, ok := strings.CutPrefix(text, "systemd ")
		if !ok {
			return 0, errors.New("unexpected systemd-run version") //l10n:ignore only logged
		}
		text = stripped
	}
	text = strings.TrimLeftFunc(text, unicode.IsSpace)
	digits := len(text) - len(strings.TrimLeft(text, "0123456789"))
	version, err := strconv.ParseUint(text[:digits], 10, 32)
	if err != nil {
		return 0, fmt.Errorf("unrecognized systemd version: %w", err) //l10n:ignore only logged
	}
	return uint32(version), nil
}

// prepareDaemonLog creates the daemon log readable by its owner only before
// systemd appends to it.
func prepareDaemonLog(path string) error {
	if parent := filepath.Dir(path); parent != path {
		if err := os.MkdirAll(parent, 0o777); err != nil {
			return err
		}
	}
	file, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return l10n.Errorf("open daemon log %s: %w", path, err)
	}
	defer file.Close() //nolint:errcheck // opened only to create and restrict the log; nothing is written
	info, err := file.Stat()
	if err != nil {
		return err
	}
	if mode := info.Mode().Perm(); mode&0o077 != 0 {
		if err := file.Chmod(mode &^ 0o077); err != nil {
			return l10n.Errorf("restrict daemon log permissions %s: %w", path, err)
		}
	}
	return nil
}

// waiterServiceOutcome is how starting the waiter as a transient user
// service ended: waiterServiceAccepted, waiterServiceRejected or
// waiterServiceUnknown.
//
//sumtype:decl
type waiterServiceOutcome interface{ isWaiterServiceOutcome() }

// waiterServiceAccepted: systemd runs the service. pid is nil when its main
// PID is unknown; a collected unit may have already exited, with PID zero.
// environment controls the launched service.
type waiterServiceAccepted struct {
	unit        string
	pid         *uint32
	environment map[string]string
}

// waiterServiceRejected: systemd confirms it holds no such unit, and no
// waiter claimed the launch, so the caller may start a detached launch.
type waiterServiceRejected struct{ reason string }

// waiterServiceUnknown: systemd may have accepted the unit, or its manager
// cannot be reached; the instance store lock chooses the sole daemon owner.
type waiterServiceUnknown struct {
	unit        string
	environment map[string]string
}

func (waiterServiceAccepted) isWaiterServiceOutcome() {}
func (waiterServiceRejected) isWaiterServiceOutcome() {}
func (waiterServiceUnknown) isWaiterServiceOutcome()  {}

// waiterLaunchIsUnclaimed is whether no waiter has locked or written the
// launch's waiter lock file: a service that failed to start while this
// holds left no waiter behind.
func waiterLaunchIsUnclaimed(path string) bool {
	file, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		return false
	}
	defer file.Close() //nolint:errcheck // lock file: closing releases the lock; nothing is written
	if locked, err := core.TryLockFile(file, false); err != nil || !locked {
		return false
	}
	info, err := file.Stat()
	unclaimed := err == nil && info.Size() == 0
	_ = core.NewFileLock(file).Release()
	return unclaimed
}

// waiterServiceSettings are the systemd options and time bounds of a
// waiter service launch.
type waiterServiceSettings struct {
	oomPolicy    bool
	startTimeout time.Duration
	queryTimeout time.Duration
}

// launchWaiterService starts waiter as a transient user service. The
// outcome is waiterServiceRejected only when systemd confirms it holds no
// such unit and no waiter claimed the launch through waiterLock, the
// launch's waiter lock file (nil: nothing to check).
func launchWaiterService(waiter *exec.Cmd, loginEnvironment map[string]string, found bool, systemdRun string, runtimeDir string, logPath string, oomPolicy bool, waiterLock *string) (waiterServiceOutcome, error) {
	return launchWaiterServiceWithTimeouts(waiter, loginEnvironment, found, systemdRun, runtimeDir, logPath, waiterServiceSettings{
		oomPolicy:    oomPolicy,
		startTimeout: systemdStartTimeout,
		queryTimeout: systemdQueryTimeout,
	}, waiterLock)
}

func launchWaiterServiceWithTimeouts(waiter *exec.Cmd, loginEnvironment map[string]string, found bool, systemdRun string, runtimeDir string, logPath string, settings waiterServiceSettings, waiterLock *string) (waiterServiceOutcome, error) {
	startTimeout, queryTimeout := settings.startTimeout, settings.queryTimeout
	environment := serviceEnvironment(loginEnvironment, found, runtimeDir)
	// The waiter's settings and removals as Rust's Command::get_envs reports
	// them. With a login environment configureHostDaemonEnvironment cleared
	// the waiter's environment first (env_clear), so get_envs lists every
	// variable the waiter sets and no removal: a later env_remove only drops
	// the name from that set. A session or launcher name the login
	// environment holds therefore stays in the service environment, as it
	// does in Rust. Without one, the waiter sets what differs from this
	// process's environment, and get_envs lists each session and launcher
	// name it removed.
	var removed []string
	if !found {
		removed = slices.Concat(daemonSessionEnvironment, daemonLauncherEnvironment)
	}
	for _, entry := range waiter.Env {
		if name, value, ok := strings.Cut(entry, "="); ok {
			if inherited, present := os.LookupEnv(name); !found && present && inherited == value {
				continue
			}
			environment[name] = value
		}
	}
	for _, name := range removed {
		delete(environment, name)
	}
	slices.Sort(removed)
	removed = slices.Compact(removed)
	removed = slices.DeleteFunc(removed, func(name string) bool {
		return name == "XDG_RUNTIME_DIR" || name == "DBUS_SESSION_BUS_ADDRESS"
	})
	environment["XDG_RUNTIME_DIR"] = runtimeDir
	environment["DBUS_SESSION_BUS_ADDRESS"] = "unix:path=" + runtimeDir + "/bus"
	for _, name := range daemonClientEnvironment {
		if index := slices.IndexFunc(waiter.Env, func(entry string) bool { return strings.HasPrefix(entry, name+"=") }); index >= 0 {
			environment[name] = waiter.Env[index][len(name)+1:]
		} else {
			delete(environment, name)
			removed = append(removed, name)
		}
	}
	if _, ok := environment["MJ_INSTANCE"]; !ok {
		removed = append(removed, "MJ_INSTANCE")
	}
	if _, ok := environment["MJ_DAEMON_PPROF_ADDR"]; !ok {
		removed = append(removed, "MJ_DAEMON_PPROF_ADDR")
	}
	token, err := randomToken()
	if err != nil {
		return nil, err
	}
	unit := "mj-daemon-" + token
	slog.Info("launching daemon waiter service", "unit", unit)
	instance, ok := core.InstanceName()
	if !ok {
		instance = "default"
	}
	names := slices.Sorted(maps.Keys(environment))
	commandEnvironment := make([]string, 0, len(names))
	for _, name := range names {
		commandEnvironment = append(commandEnvironment, name+"="+environment[name])
	}
	args := []string{"--user", "--collect", "--quiet",
		"--unit=" + unit,
		"--description=Mjolnir daemon waiter (" + instance + ")",
		"-p", "KillMode=process", "-p", "Type=exec"}
	if settings.oomPolicy {
		args = append(args, "-p", "OOMPolicy=continue")
	}
	// The service also receives the user manager's environment. Pass values
	// only via our environment, never in world-readable process arguments.
	for _, name := range names {
		args = append(args, "--setenv="+name)
	}
	for _, name := range removed {
		args = append(args, "-p", "UnsetEnvironment="+name)
	}
	if waiter.Dir == "" {
		return nil, errors.New("daemon waiter has no working directory") //l10n:ignore invariant: the waiter command always has a directory
	}
	args = append(args, "--working-directory="+waiter.Dir)
	absoluteLog, err := core.AbsolutePath(logPath)
	if err != nil {
		return nil, err
	}
	for _, name := range []string{"StandardOutput=append:", "StandardError=append:"} {
		args = append(args, "-p", name+absoluteLog)
	}
	args = append(args, "--", fmt.Sprintf("/proc/%d/exe", os.Getpid()))
	addedEnvironment := false
	for _, argument := range waiter.Args[1:] {
		if argument == "--" && !addedEnvironment {
			// A user service also inherits the manager's environment. Give
			// the waiter the complete set of names authorized for its
			// child.
			args = append(args, "--clean-environment")
			for _, name := range names {
				args = append(args, "--keep-env="+escapeSystemdArgument(name))
			}
			addedEnvironment = true
		}
		args = append(args, escapeSystemdArgument(argument))
	}
	command := exec.Command(systemdRun, args...)
	command.Env = commandEnvironment
	if err := prepareDaemonLog(absoluteLog); err != nil {
		return nil, err
	}
	result, err := runSystemdCommand(command, startTimeout, "systemd command")
	if err != nil {
		return nil, err
	}
	if result.Status == nil {
		slog.Warn("daemon waiter service start timed out", "timeout", startTimeout)
		return waiterServiceUnknown{unit: unit, environment: serviceControlEnvironment(environment)}, nil
	}
	if !result.Status.Success() {
		state, unreachable := queryServiceStateWithTimeout(environment, unit, queryTimeout)
		if unreachable != nil {
			// A bus outage can hide a live accepted unit. The instance lock
			// selects one owner, and the daemon reports unsafe worker
			// ancestry.
			slog.Warn("user manager could not be reached; waiting for daemon", "reason", unreachable, "stderr", core.LossyUTF8(result.Stderr))
			return waiterServiceUnknown{unit: unit, environment: serviceControlEnvironment(environment)}, nil
		}
		if state != nil && !*state && (waiterLock == nil || waiterLaunchIsUnclaimed(*waiterLock)) {
			reason := core.LossyUTF8(result.Stderr)
			slog.Warn("daemon waiter service was not accepted; trying detached launch", "reason", reason)
			return waiterServiceRejected{reason: reason}, nil
		}
		if state != nil && !*state {
			slog.Warn("daemon waiter service already claimed or cannot verify its launch; waiting for its outcome", "unit", unit)
		}
		// A failed or ambiguous acknowledgement cannot prove that systemd
		// did not accept the launch. Keep waiting without racing an adopted
		// waiter.
		slog.Warn("daemon waiter service start was ambiguous; waiting for the instance owner", "stderr", core.LossyUTF8(result.Stderr))
		return waiterServiceUnknown{unit: unit, environment: serviceControlEnvironment(environment)}, nil
	}
	var pid *uint32
	output, err := runSystemdCommand(userSystemctl(environment, "--user", "show", "--value", "--property=MainPID", unit), queryTimeout, "systemd command")
	switch {
	case err != nil:
		slog.Warn("could not query daemon waiter MainPID", "error", err)
	case output.Status == nil:
		slog.Warn("could not query daemon waiter MainPID: timed out")
	case !output.Status.Success():
		slog.Warn("could not query daemon waiter MainPID", "stderr", core.LossyUTF8(output.Stderr))
	default:
		value := strings.TrimSpace(core.LossyUTF8(output.Stdout))
		if parsed, err := strconv.ParseUint(value, 10, 32); err != nil {
			slog.Warn("invalid daemon waiter MainPID", "error", err, "value", value)
		} else {
			known := uint32(parsed)
			pid = &known
		}
	}
	return waiterServiceAccepted{unit: unit, pid: pid, environment: serviceControlEnvironment(environment)}, nil
}

// userSystemctl is `systemctl args` with exactly environment. As Rust's
// Command does, a PATH given to the child is also where its program is
// looked up.
func userSystemctl(environment map[string]string, args ...string) *exec.Cmd {
	command := exec.Command("systemctl", args...)
	names := slices.Sorted(maps.Keys(environment))
	command.Env = make([]string, 0, len(names))
	for _, name := range names {
		command.Env = append(command.Env, name+"="+environment[name])
	}
	if path, ok := environment["PATH"]; ok {
		if resolved, found := harnessinstall.FindExecutableOnPath("systemctl", path, true); found {
			command.Path, command.Err = resolved, nil
		} else {
			command.Err = &exec.Error{Name: "systemctl", Err: exec.ErrNotFound}
		}
	}
	return command
}

// queryServiceState is whether systemd holds unit active or pending: false
// when it is missing, inactive or failed with no job; nil when unknown. The
// error is why the user manager cannot be reached.
func queryServiceState(environment map[string]string, unit string) (*bool, error) {
	return queryServiceStateWithTimeout(environment, unit, systemdQueryTimeout)
}

func queryServiceStateWithTimeout(environment map[string]string, unit string, timeout time.Duration) (*bool, error) {
	yes, no := true, false
	queryEnvironment := maps.Clone(environment)
	// systemctl's connection errors are parsed below; keep them stable.
	queryEnvironment["LC_ALL"] = "C"
	output, err := runSystemdCommand(userSystemctl(queryEnvironment, "--user", "show", "--property=LoadState,ActiveState,Job", unit), timeout, "systemd command")
	if err != nil {
		slog.Warn("could not query daemon waiter service state", "error", err)
		return nil, nil
	}
	if output.Status == nil {
		// A stalled query proves neither acceptance nor absence. Report
		// unknown so callers keep the launch's ambiguity decision.
		slog.Warn("could not query daemon waiter service state: timed out")
		return nil, nil
	}
	if !output.Status.Success() {
		stderr := core.LossyUTF8(output.Stderr)
		slog.Warn("could not query daemon waiter service state", "stderr", stderr)
		if strings.HasPrefix(strings.TrimLeftFunc(stderr, unicode.IsSpace), "Failed to connect to") && strings.Contains(stderr, "bus") {
			return nil, errors.New(strings.TrimSpace(stderr))
		}
		if reason := probeUserManager(environment); reason != nil {
			return nil, fmt.Errorf("%w; systemctl: %s", reason, strings.TrimSpace(stderr)) //l10n:ignore only logged
		}
		return nil, nil
	}
	if !utf8.Valid(output.Stdout) {
		return nil, nil
	}
	var load, active, job *string
	for _, line := range rustLines(string(output.Stdout)) {
		name, value, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		switch name {
		case "LoadState":
			load = &value
		case "ActiveState":
			active = &value
		case "Job":
			job = &value
		}
	}
	if load == nil || active == nil || job == nil {
		return nil, nil
	}
	if *job != "" && *job != "0" && *job != "0 /" {
		return &yes, nil
	}
	switch {
	case *load == "not-found":
		return &no, nil
	case *load == "loaded" && (*active == "inactive" || *active == "failed"):
		return &no, nil
	case *load == "loaded" && (*active == "activating" || *active == "active" || *active == "reloading"):
		return &yes, nil
	}
	return nil, nil
}

// escapeSystemdArgument doubles `$` and `%` so systemd passes a literal
// argument through instead of expanding it.
func escapeSystemdArgument(argument string) string {
	var escaped strings.Builder
	escaped.Grow(len(argument))
	for index := 0; index < len(argument); index++ {
		escaped.WriteByte(argument[index])
		if argument[index] == '$' || argument[index] == '%' {
			escaped.WriteByte(argument[index])
		}
	}
	return escaped.String()
}

// retireLegacyNode retires the `mj node` that releases 2.66.0 through
// 2.70.x started beside every host daemon. That node exits when it loses
// its daemon and finds no `node-endpoint.json`, so removing the file here,
// after the old daemon is gone and before its replacement starts, retires
// it. Delete this once no supported upgrade starts from those releases.
func retireLegacyNode() {
	data := core.CurrentDataLayout().Root()
	for _, name := range []string{"node-endpoint.json", "node-id", "node.lock"} {
		if err := client.RemoveFile(filepath.Join(data, name)); err != nil && !errors.Is(err, fs.ErrNotExist) {
			slog.Warn("could not remove a file of the retired node", "error", err, "file", name)
		}
	}
}

func randomToken() (string, error) {
	bytes := make([]byte, 32)
	if _, err := rand.Read(bytes); err != nil {
		return "", l10n.Errorf("generate the daemon token: %v", err)
	}
	return core.LowerHex(bytes), nil
}

func checkStoreReadiness(ctx context.Context) error {
	return store.CheckReadCompatibility()
}

func pingDaemon(ctx context.Context, daemon *client.DaemonClient) error {
	reply, err := daemon.RequestSingle(ctx, client.DaemonActionPing{})
	if err != nil {
		return err
	}
	if _, ok := reply.(client.DaemonReplyPong); !ok {
		return l10n.Errorf("unexpected startup reply %s", client.DaemonReplyDebug(reply))
	}
	return nil
}

// daemonBuild is how the running daemon's build stands against this
// client's.
type daemonBuild struct {
	// release compares the release versions alone (-1, 0, 1 for the daemon
	// older, the same, newer), for the steps that apply only across
	// releases: replacing an older release before connecting to it, and an
	// attached client's re-execution into an upgraded release.
	release int
	// order is the full order: release, then commit time, then executable
	// time.
	order client.DaemonBuildOrder
}

func (b daemonBuild) daemonIsNewer() bool {
	return b.order == client.DaemonBuildOrderNewer
}

// daemonBuildOf is the one place a client decides whether the running
// daemon is newer than itself (Rust `daemon_build`). Ordinary startup, the
// development refresh and `mj daemon restart` all ask here while they hold
// the startup lock, so the answer they act on is the one for the daemon
// that lock lets them replace.
func daemonBuildOf(metadata *client.DaemonMetadata, placement *client.DaemonPlacement) (daemonBuild, error) {
	daemon, err := client.BuildIdentityParse(metadata.BuildVersion)
	if err != nil {
		return daemonBuild{}, l10n.Errorf("parse daemon build version: %w", err)
	}
	this := client.ThisBuild()
	// A daemon in a container runs the image's `mj`, whose file times are
	// the image's: the same version and revision is the same build.
	var order client.DaemonBuildOrder
	if _, inContainer := placement.Container(); inContainer && daemon.SameSource(*this) {
		order = client.DaemonBuildOrderSame
	} else {
		order = client.CompareDaemonBuild(&daemon, this)
	}
	release := daemon.CompareRelease(*this)
	switch {
	case release < 0:
		release = -1
	case release > 0:
		release = 1
	}
	return daemonBuild{release: release, order: order}, nil
}

// daemonBuildNotice is the sentence naming both builds, followed by what
// this client does.
func daemonBuildNotice(metadata *client.DaemonMetadata, decision string) string {
	daemon := metadata.BuildVersion
	if build, err := client.BuildIdentityParse(metadata.BuildVersion); err == nil {
		daemon = build.Describe()
	}
	return l10n.F("The running daemon is build %s; this client is build %s. %s", daemon, client.ThisBuild().Describe(), decision)
}

// keptDaemonNoticeSaid is whether keptDaemonNotice has spoken.
var keptDaemonNoticeSaid atomic.Bool

// keptDaemonNotice says once per process that this client keeps using a
// daemon it will not replace. Every command, and every dashboard action,
// comes through startup, and the reason does not change between them.
func keptDaemonNotice(message string) {
	if !keptDaemonNoticeSaid.Swap(true) {
		startupNotice(message)
	}
}

// existingDaemon is what the running daemon, if any, is to this client.
//
//sumtype:decl
type existingDaemon interface{ isExistingDaemon() }

// existingDaemonAbsent: none runs, so one has to be started.
type existingDaemonAbsent struct{}

type existingDaemonExitedContainer struct{ metadata client.DaemonMetadata }

type existingDaemonPendingContainer struct{ record client.ContainerDaemonRecord }

type existingDaemonReplaced struct{}

// existingDaemonUnanswered: a recorded daemon still owns the store or has a
// live process.
type existingDaemonUnanswered struct{ metadata client.DaemonMetadata }

// existingDaemonUse: it answers and this client may use it.
type existingDaemonUse struct{ daemon *client.DaemonClient }

// existingDaemonReplace: it answers but has to be replaced first. notice is
// what to tell the person when the replacement starts.
type existingDaemonReplace struct {
	metadata  client.DaemonMetadata
	placement client.DaemonPlacement
	notice    *string
}

func (existingDaemonAbsent) isExistingDaemon()           {}
func (existingDaemonExitedContainer) isExistingDaemon()  {}
func (existingDaemonPendingContainer) isExistingDaemon() {}
func (existingDaemonReplaced) isExistingDaemon()         {}
func (existingDaemonUnanswered) isExistingDaemon()       {}
func (existingDaemonUse) isExistingDaemon()              {}
func (existingDaemonReplace) isExistingDaemon()          {}

// inspectExistingDaemon is the one decision about the running daemon. Wire
// compatibility alone does not imply application readiness: an older
// release may lack migrations or fixes without changing the protocol. A
// same-version development build can also need a migration. Only the
// replacement daemon may perform that work.
//
// Deciding needs the startup lock in either mode, so the daemon it looks at
// is not being started or replaced meanwhile. Only an exclusive holder may
// act on existingDaemonReplace, through prepareExistingDaemon.
func inspectExistingDaemon(ctx context.Context, held *sharedStartGuard) (existingDaemon, error) {
	return decideExistingDaemon(ctx)
}

// daemonReleaseKind is how a recorded daemon stands toward its store.
type daemonReleaseKind int

const (
	daemonReleaseStillOwned daemonReleaseKind = iota
	daemonReleaseExited
	daemonReleaseReplaced
	daemonReleaseUnknown
)

// daemonRelease is Rust's `DaemonRelease`; reason is set for
// daemonReleaseUnknown.
type daemonRelease struct {
	kind   daemonReleaseKind
	reason string
}

func sameDaemonEndpoint(current, previous *client.DaemonMetadata) bool {
	return current.Address == previous.Address && current.Token == previous.Token
}

func matchingContainerOwner(metadata *client.DaemonMetadata) (*client.ContainerDaemonRecord, error) {
	record, err := client.ReadContainerOwner()
	if err != nil {
		return nil, err
	}
	if record != nil && record.Matches(metadata) {
		return record, nil
	}
	return nil, nil
}

func missingContainerOwnerReason(err error) string {
	record := l10n.T("daemon.json records a container daemon (pid: 0) without a matching daemon-container.json owner record.")
	if err != nil {
		record = l10n.F("daemon.json records a container daemon (pid: 0) without a matching daemon-container.json owner record (%s).", err)
	}
	return record + " " + l10n.T("Mjolnir cannot verify whether it exited. Verify that no container daemon is running, then run `mj daemon stop --force` to clear the stale record.")
}

func probeDaemonRelease(ctx context.Context, metadata *client.DaemonMetadata) (daemonRelease, error) {
	owner, decided := func() (*client.ContainerDaemonRecord, *daemonRelease) {
		if current, err := client.ReadMetadataAny(); err == nil && !sameDaemonEndpoint(&current, metadata) {
			return nil, &daemonRelease{kind: daemonReleaseReplaced}
		}
		if metadata.Pid == 0 {
			record, err := matchingContainerOwner(metadata)
			if err == nil && record != nil {
				return record, nil
			}
			return nil, &daemonRelease{kind: daemonReleaseUnknown, reason: missingContainerOwnerReason(err)}
		}
		guard, err := controller.ControllerStoreGuardTryAcquire()
		switch {
		case err != nil:
			return nil, &daemonRelease{kind: daemonReleaseUnknown, reason: err.Error()}
		case guard == nil:
			return nil, &daemonRelease{kind: daemonReleaseStillOwned}
		}
		// The daemon released the store and is exiting. Nothing is
		// signalled here, so a PID that still exists is waited for even when
		// its command line is already gone. Startup waits without a timeout,
		// so hostPIDOf must recognize a PID that another process has taken.
		owned := hostPIDOf(metadata) != hostPIDNotDaemon
		guard.Drop()
		if owned {
			return nil, &daemonRelease{kind: daemonReleaseStillOwned}
		}
		return nil, &daemonRelease{kind: daemonReleaseExited}
	}()
	if decided != nil {
		return *decided, nil
	}
	status := probeContainerDaemon(ctx, owner.Runtime, owner.ContainerID)
	switch status.kind {
	case containerDaemonRunning:
		return daemonRelease{kind: daemonReleaseStillOwned}, nil
	case containerDaemonExited:
		return daemonRelease{kind: daemonReleaseExited}, nil
	case containerDaemonUnknown:
		return daemonRelease{kind: daemonReleaseUnknown, reason: status.reason}, nil
	}
	panic(fmt.Sprintf("unclassified container daemon status %v", status.kind))
}

// unreadableContainerOwnerError is the refusal to go on past a
// daemon-container.json that cannot be read, with what to do about it.
func unreadableContainerOwnerError(cause error) error {
	return l10n.Errorf("Verify that no container daemon is running, then run `mj daemon stop --force` to clear the unreadable daemon-container.json: %w", cause)
}

func unpublishedContainer(ctx context.Context) (existingDaemon, error) {
	record, err := client.ReadContainerOwner()
	if err != nil {
		return nil, unreadableContainerOwnerError(err)
	}
	if record == nil {
		return existingDaemonAbsent{}, nil
	}
	return existingDaemonPendingContainer{record: *record}, nil
}

func unanswered(ctx context.Context, metadata client.DaemonMetadata) (existingDaemon, error) {
	release, err := probeDaemonRelease(ctx, &metadata)
	if err != nil {
		return nil, err
	}
	switch release.kind {
	case daemonReleaseExited:
		if metadata.Pid == 0 {
			return existingDaemonExitedContainer{metadata: metadata}, nil
		}
		return unpublishedContainer(ctx)
	case daemonReleaseReplaced:
		return existingDaemonReplaced{}, nil
	case daemonReleaseStillOwned:
		return existingDaemonUnanswered{metadata: metadata}, nil
	case daemonReleaseUnknown:
		return nil, errors.New(release.reason)
	}
	panic(fmt.Sprintf("unclassified daemon release %v", release.kind))
}

func decideExistingDaemon(ctx context.Context) (existingDaemon, error) {
	metadata, err := client.ReadMetadataAny()
	if err != nil {
		if _, stopped := client.DaemonNotRunningOf(err); !stopped {
			guard, guardErr := controller.ControllerStoreGuardTryAcquire()
			if guardErr != nil {
				return nil, l10n.Errorf("check controller ownership after failing to read daemon.json: %w", guardErr)
			}
			if guard == nil {
				return nil, l10n.Errorf("the controller store is owned but daemon.json is unreadable: %w", err)
			}
			guard.Drop()
		}
		return unpublishedContainer(ctx)
	}
	if err := client.EnsureSupportedDaemonProtocol(metadata); err != nil {
		verdict, uerr := unanswered(ctx, metadata)
		if uerr != nil {
			return nil, uerr
		}
		if _, still := verdict.(existingDaemonUnanswered); still {
			return nil, err
		}
		return verdict, nil
	}
	if metadata.ProtocolVersion < client.ProtocolVersion {
		var placement client.DaemonPlacement
		if metadata.Pid == 0 {
			// A reachable pre-tracking container can name its engine via
			// Identity. Its endpoint alone cannot establish ownership on
			// exit.
			placement = daemonIdentityOrLegacy(ctx, &metadata).Placement
		} else {
			placement = legacyPlacement(metadata.Pid)
		}
		if _, inContainer := placement.Container(); !inContainer || placement.Runtime == nil {
			verdict, err := unanswered(ctx, metadata)
			if err != nil {
				return nil, err
			}
			if _, still := verdict.(existingDaemonUnanswered); !still {
				return verdict, nil
			}
		}
		build, err := daemonBuildOf(&metadata, &placement)
		if err != nil {
			return nil, err
		}
		if build.daemonIsNewer() {
			return nil, l10n.Errorf("refusing to replace a newer daemon with this client: %s",
				daemonBuildNotice(&metadata, l10n.T("Run the daemon's build instead.")))
		}
		return existingDaemonReplace{metadata: metadata, placement: placement}, nil
	}
	daemon, err := client.DaemonClientConnect(ctx, metadata)
	if err != nil {
		return unanswered(ctx, metadata)
	}
	// Discovery has no outer readiness clock. A silent endpoint must let
	// prepareExistingDaemon check ownership and update its wait notice.
	pinging, cancel := context.WithTimeout(ctx, 2*time.Second)
	err = pingDaemon(pinging, daemon)
	cancel()
	if err != nil {
		daemon.Close()
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return unanswered(ctx, metadata)
	}
	// This protocol reports its own placement. A failed discovery cannot
	// safely decide whether to use or replace it, and may have interrupted
	// the connection.
	identity, err := requestDaemonIdentity(ctx, daemon)
	if err != nil {
		daemon.Close()
		return nil, l10n.Errorf("read the running daemon's identity: %w", err)
	}
	placement := daemonPlacement(&metadata, &identity.Placement)
	build, err := daemonBuildOf(&metadata, &placement)
	if err != nil {
		daemon.Close()
		return nil, err
	}
	// A container daemon's store is in its volume; the host store says
	// nothing about it. The daemon reports its own migration failure.
	if _, inContainer := placement.Container(); !inContainer {
		if err := checkStoreReadiness(ctx); err != nil {
			var mismatch core.StoreSchemaMismatch
			needsMigration := false
			if errors.As(err, &mismatch) {
				_, needsMigration = mismatch.Reason.(core.StoreSchemaMismatchReasonNeedsMigration)
			}
			daemon.Close()
			if !needsMigration {
				return nil, err
			}
			if build.daemonIsNewer() {
				return nil, l10n.Errorf("a newer daemon has not completed database initialization: %w", err)
			}
			return existingDaemonReplace{metadata: metadata, placement: placement}, nil
		}
	}
	switch build.order {
	case client.DaemonBuildOrderSame:
		// Settings choose where the daemon runs; the next client of the same
		// build moves it there through the ordinary handoff, which leaves
		// workers running.
		running, runningInContainer := placement.Container()
		// A configuration this client cannot read leaves the daemon be.
		configuredKnown := false
		configured, configuredInContainer := "", false
		if config, err := loadDaemonConfig(ctx); err == nil {
			resolved, err := resolvePlacement(ctx, &config)
			if err != nil {
				slog.Warn("could not resolve where Settings run the daemon", "error", err.Error())
			} else {
				configuredKnown = true
				configured, configuredInContainer = configuredPlacementContainerName(resolved)
			}
		}
		if configuredKnown && (configuredInContainer != runningInContainer || configured != running) {
			var notice string
			if configuredInContainer {
				notice = l10n.F("Settings run the Mjolnir daemon in container %s; moving it there.", configured)
			} else {
				notice = l10n.T("Settings run the Mjolnir daemon on this computer; moving it out of its container.")
			}
			daemon.Close()
			return existingDaemonReplace{metadata: metadata, placement: placement, notice: &notice}, nil
		}
	case client.DaemonBuildOrderOlder:
		notice := daemonBuildNotice(&metadata, l10n.T("This client's build is newer; replacing the daemon."))
		daemon.Close()
		return existingDaemonReplace{metadata: metadata, placement: placement, notice: &notice}, nil
	// Same release, protocol and readable store: the older client can use
	// the newer daemon, and must not replace it.
	case client.DaemonBuildOrderNewer:
		keptDaemonNotice(daemonBuildNotice(&metadata,
			l10n.T("The daemon's build is newer, so it keeps running and this client uses it.")))
	case client.DaemonBuildOrderUnknown:
		keptDaemonNotice(daemonBuildNotice(&metadata,
			l10n.T("Mjolnir cannot tell which build is newer, so the daemon keeps running and this "+
				"client uses it. Run `mj daemon restart` to replace it with this build.")))
	}
	return existingDaemonUse{daemon: daemon}, nil
}

// preparedDaemon is Rust's `PreparedDaemon`: ready when set, otherwise
// launch one, after priorUnpublished when a container launch was pending.
type preparedDaemon struct {
	ready            *client.DaemonClient
	priorUnpublished *client.ContainerDaemonRecord
}

// prepareExistingDaemon acts on decideExistingDaemon while holding the
// startup lock exclusively: use the running daemon, or replace it and
// report that none is running yet. A recorded daemon that does not answer is
// waited for until it answers or provably exits; starting another beside it
// could leave two daemons serving one instance.
func prepareExistingDaemon(ctx context.Context, startup startLockHeld, prepared *preparedDaemonLaunch, cancelled **atomic.Bool) (preparedDaemon, error) {
	asked := time.Now()
	noticeAt := asked.Add(startNoticeDelay)
	for {
		existing, err := runCancellable(ctx, *cancelled, decideExistingDaemon)
		if err != nil {
			return preparedDaemon{}, err
		}
		switch existing := existing.(type) {
		case existingDaemonAbsent:
			return preparedDaemon{}, nil
		case existingDaemonUse:
			return preparedDaemon{ready: existing.daemon}, nil
		case existingDaemonExitedContainer:
			if err := clearExitedDaemon(&existing.metadata); err != nil {
				return preparedDaemon{}, err
			}
		case existingDaemonPendingContainer:
			adoption, err := runCancellable(ctx, *cancelled, func(ctx context.Context) (containerAdoption, error) {
				return adoptContainerDaemon(ctx, &existing.record)
			})
			if err != nil {
				return preparedDaemon{}, err
			}
			if adoption == containerAdoptionExited {
				record := existing.record
				return preparedDaemon{priorUnpublished: &record}, nil
			}
		case existingDaemonReplaced:
		case existingDaemonReplace:
			if existing.notice != nil {
				startupNotice(*existing.notice)
			} else {
				slog.Info("the daemon is an older protocol or release, or its store needs a migration; replacing it",
					"daemon_protocol", existing.metadata.ProtocolVersion,
					"client_protocol", client.ProtocolVersion,
					"daemon_build", existing.metadata.BuildVersion)
			}
			if err := checkCancelled(*cancelled); err != nil {
				return preparedDaemon{}, err
			}
			*cancelled = nil
			if err := replaceDaemon(ctx, startup, &existing.metadata, &existing.placement, prepared); err != nil {
				return preparedDaemon{}, err
			}
		case existingDaemonUnanswered:
			if !time.Now().Before(noticeAt) {
				waited := int64(time.Since(asked) / time.Second)
				slog.Info("the recorded daemon has not answered and has not exited",
					"pid", existing.metadata.Pid,
					"address", existing.metadata.Address.String(),
					"waited_s", waited)
				startupNotice(l10n.F("The Mjolnir daemon at %s has not answered for %ds and is still running; waiting for it to answer or exit.",
					existing.metadata.Address, waited))
				noticeAt = time.Now().Add(startupNoticeInterval())
			}
			if err := runCancellableStep(ctx, *cancelled, func(ctx context.Context) error {
				return sleepContext(ctx, client.RetryDelay)
			}); err != nil {
				return preparedDaemon{}, err
			}
		}
	}
}

func pendingContainerMetadata(record *client.ContainerDaemonRecord) client.DaemonMetadata {
	protocol := client.ProtocolVersion
	if record.ProtocolVersion != nil {
		protocol = *record.ProtocolVersion
	}
	runtime := record.Runtime
	return client.DaemonMetadata{
		ProtocolVersion: protocol,
		Pid:             0,
		Address:         record.Address,
		Token:           record.Token,
		StartedAt:       record.StartedAt,
		BuildVersion:    "",
		InstanceID:      "",
		Placement: client.DaemonPlacement{
			Kind:    client.DaemonPlacementKindContainer,
			Name:    record.ContainerName,
			Runtime: &runtime,
		},
	}
}

func connectReadyContainer(ctx context.Context, metadata *client.DaemonMetadata) (*client.DaemonClient, error) {
	daemon, err := client.DaemonClientConnect(ctx, *metadata)
	if err != nil {
		return nil, err
	}
	if err := pingDaemon(ctx, daemon); err != nil {
		daemon.Close()
		return nil, err
	}
	return daemon, nil
}

func requestDaemonIdentity(ctx context.Context, daemon *client.DaemonClient) (client.DaemonIdentity, error) {
	reply, err := daemon.RequestSingle(ctx, client.DaemonActionIdentity{})
	if err != nil {
		return client.DaemonIdentity{}, err
	}
	if identity, ok := reply.(client.DaemonReplyIdentity); ok {
		return identity.Identity, nil
	}
	return client.DaemonIdentity{}, l10n.Errorf("unexpected daemon identity reply %s", client.DaemonReplyDebug(reply))
}

func containerDaemonMayBeAlive(ctx context.Context, runtime core.DaemonRuntime, id string) bool {
	return probeContainerDaemon(ctx, runtime, id).kind != containerDaemonExited
}

type containerAdoption int

const (
	containerAdoptionPublished containerAdoption = iota
	containerAdoptionExited
)

func adoptContainerDaemon(ctx context.Context, record *client.ContainerDaemonRecord) (containerAdoption, error) {
	switch status := probeContainerDaemon(ctx, record.Runtime, record.ContainerID); status.kind {
	case containerDaemonExited:
		return containerAdoptionExited, nil
	case containerDaemonUnknown:
		return 0, errors.New(status.reason)
	case containerDaemonRunning:
	}

	metadata := pendingContainerMetadata(record)
	outcome := waitForReadyDaemon(ctx,
		func(ctx context.Context) bool {
			return containerDaemonMayBeAlive(ctx, record.Runtime, record.ContainerID)
		},
		func(ctx context.Context) (client.DaemonIdentity, error) {
			daemon, err := connectReadyContainer(ctx, &metadata)
			if err != nil {
				return client.DaemonIdentity{}, err
			}
			defer daemon.Close()
			return requestDaemonIdentity(ctx, daemon)
		},
		func(waited time.Duration) {
			startupNotice(l10n.F("Mjolnir daemon container %s has been starting for %ds; still waiting.",
				record.ContainerName, int64(waited/time.Second)))
		},
		// What it says is in its own volume.
		func() string { return "" },
	)
	switch outcome.kind {
	case startupOutcomeReady:
		identity := outcome.ready
		if record.APIAddress != nil && record.APIToken != nil {
			if err := client.WriteAPIEndpoint(&client.APIEndpointMetadata{
				Address:         *record.APIAddress,
				Token:           *record.APIToken,
				Pid:             0,
				InstanceID:      identity.InstanceID,
				ProtocolVersion: metadata.ProtocolVersion,
			}); err != nil {
				return 0, err
			}
		}
		published := metadata
		published.Placement = daemonPlacement(&metadata, &identity.Placement)
		published.BuildVersion = identity.BuildVersion
		published.InstanceID = identity.InstanceID
		if err := writeLauncherMetadata(&published); err != nil {
			return 0, err
		}
		return containerAdoptionPublished, nil
	case startupOutcomeExited:
		return containerAdoptionExited, nil
	case startupOutcomeStillStarting:
		return 0, errors.New(startupWaitFailure(l10n.F("container %s", record.ContainerName), outcome.step, outcome.lastError, outcome.probePending))
	}
	panic(fmt.Sprintf("unclassified startup outcome %v", outcome.kind))
}

// configChange is what stopping the running daemon is for: a restart, or a
// replacement by another build.
type configChange int

const (
	configChangeRestart configChange = iota
	configChangeReplace
)

// ensureConfigLoads refuses to stop a daemon when the one that would replace
// it cannot read the configuration and would exit at startup, leaving the
// instance stopped. change says which of the two the refusal is for.
func ensureConfigLoads(configPath string, change configChange) error {
	if _, err := core.ConfigLoadFrom(configPath); err != nil {
		switch change {
		case configChangeRestart:
			return l10n.Errorf("%s. The Mjolnir daemon was not restarted; fix the configuration and try again.", err)
		case configChangeReplace:
			return l10n.Errorf("%s. The Mjolnir daemon was not replaced; fix the configuration and try again.", err)
		}
		panic("unclassified configuration change")
	}
	return nil
}

// RestartedDaemon is the daemon a restart produced.
type RestartedDaemon struct {
	Pid uint32
	// RunsThisBuild is whether the daemon runs this client's build, as the
	// daemon reports it (nil: unknown).
	RunsThisBuild *bool
}

// restartAttempts is how many times a restart stops the daemon it finds and
// starts its own.
//
// The startup lock excludes a client that has not started its daemon yet,
// but not one that started it just before this restart took the lock, so
// one retry is worth making. A second loss means that client is producing
// daemons faster than they can be replaced, which is a report rather than a
// race to keep running.
const restartAttempts = 2

// stopInstance stops this instance, including when the daemon is already
// absent. The startup lock is held throughout, so a stop cannot call the
// daemon absent while another client is still launching it. It returns
// whether a running daemon was stopped.
func stopInstance(ctx context.Context, force bool) (bool, error) {
	if err := core.EnsureMayControlStore(core.CurrentDataLayout().Root(), "stop the Mjolnir daemon"); err != nil {
		return false, err
	}
	startup, err := acquireStartGuard(ctx, core.CurrentDataLayout().DaemonStartLock())
	if err != nil {
		return false, err
	}
	defer startup.release()
	return stopInstanceHolding(ctx, startup, force)
}

// stopInstanceHolding is stopInstance for a caller that already holds the
// startup lock and needs it held after the stop, as `mj daemon fence` does.
func stopInstanceHolding(ctx context.Context, guard *daemonStartGuard, force bool) (bool, error) {
	startup := heldStartLock(guard)
	fallback := stopFallbackGraceful
	if force {
		fallback = stopFallbackForce
	}
	if err := cleanupLaunchFiles(); err != nil {
		return false, err
	}
	var absentDeadline *time.Time
	stoppedAny := false
	var stopped bool
stopping:
	for {
		metadata, err := client.ReadMetadataAny()
		switch {
		case err == nil:
			absentDeadline = nil
			switch core.StopAfterProbe(core.StopProbeObservationMetadataAvailable) {
			case core.StopProbeDecisionContactDaemon:
			default:
				panic("unreachable")
			}
			stoppedNow, err := stopDaemon(ctx, startup, &metadata, fallback, nil)
			if err != nil {
				return false, err
			}
			stoppedAny = stoppedAny || stoppedNow
			if current, err := client.ReadMetadataAny(); err == nil && !sameDaemonEndpoint(&current, &metadata) {
				continue
			}
			if metadata.Pid == 0 {
				stopped = stoppedAny
				break stopping
			}
			if err := clearExitedDaemon(&metadata); err != nil {
				return false, err
			}
		case isDaemonNotRunning(err):
			if absentDeadline == nil {
				deadline := time.Now().Add(client.StopTimeout)
				absentDeadline = &deadline
			}
			deadline := *absentDeadline
			record, ownerErr := client.ReadContainerOwner()
			switch {
			case ownerErr == nil && record != nil:
				stoppedNow, err := stopPendingContainer(ctx, startup, record, force)
				if err != nil {
					return false, err
				}
				stopped = stoppedNow || stoppedAny
				break stopping
			case ownerErr != nil && force:
				if err := clearUnreadableContainerOwner(); err != nil {
					return false, err
				}
				stopped = true
				break stopping
			case ownerErr != nil:
				return false, unreadableContainerOwnerError(ownerErr)
			}
			free, err := fencedStoreIsFree()
			if err != nil {
				return false, err
			}
			observation := core.StopProbeObservationStoreBusy
			switch {
			case free:
				observation = core.StopProbeObservationStoreFree
			case !time.Now().Before(deadline):
				observation = core.StopProbeObservationStoreBusyTimedOut
			}
			switch core.StopAfterProbe(observation) {
			case core.StopProbeDecisionReportAbsent:
				stopped = stoppedAny
				break stopping
			case core.StopProbeDecisionWait:
				if err := sleepContext(ctx, client.RetryDelay); err != nil {
					return false, err
				}
			case core.StopProbeDecisionReportStillRunning:
				return false, l10n.Errorf("daemon store is still owned after the stop deadline")
			default:
				panic("unreachable")
			}
		default:
			return false, err
		}
	}
	retireLegacyNode()
	return stopped, nil
}

// cleanupLaunchFiles removes the admission and waiter files earlier launches
// left behind.
func cleanupLaunchFiles() error {
	directory := core.CurrentDataLayout().DaemonLaunchesDir()
	if err := core.CreateOwnerOnlyDirectory(directory); err != nil {
		return err
	}
	// Admission files are never locked by cleanup: doing so could make a
	// stale daemon mistake cleanup for its live launch client. Waiter
	// files are removed only while locked, so live waiters remain visible.
	entries, err := os.ReadDir(directory)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if !entry.Type().IsRegular() {
			continue
		}
		name := entry.Name()
		path := filepath.Join(directory, name)
		if !utf8.ValidString(name) || !strings.HasPrefix(name, "launch-") || !strings.HasSuffix(name, ".lock") {
			continue
		}
		if strings.HasSuffix(name, ".waiter.lock") {
			file, err := os.OpenFile(path, os.O_RDWR, 0)
			if errors.Is(err, fs.ErrNotExist) {
				continue
			}
			if err != nil {
				return l10n.Errorf("open old daemon waiter lock: %w", err)
			}
			locked, err := core.TryLockFile(file, false)
			if err != nil {
				_ = file.Close()
				return l10n.Errorf("lock old daemon waiter: %w", err)
			}
			if !locked {
				_ = file.Close()
				continue
			}
			lock := core.NewFileLock(file)
			if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
				slog.Warn("could not remove old daemon waiter lock", "error", err, "path", path)
			}
			if err := releaseFileLock(lock); err != nil {
				return err
			}
		} else if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return l10n.Errorf("remove stale daemon admission %s: %w", path, err)
		}
	}
	return nil
}

// releaseFileLock releases lock and closes its file, reporting an unlock
// failure; Rust's FileLock::release drops the file after unlocking it.
func releaseFileLock(lock *core.FileLock) error {
	file := lock.File()
	err := lock.Release()
	_ = file.Close()
	return err
}

// dropFileLock is Rust's drop of a FileLock: the lock is released, an
// unlock failure logged, and the file closed.
func dropFileLock(lock *core.FileLock) {
	file := lock.File()
	lock.Drop()
	_ = file.Close()
}

// fencedStoreIsFree probes whether no daemon owns the store. It never
// waits: a fence another process holds means the store is not free.
func fencedStoreIsFree() (bool, error) {
	layout := core.CurrentDataLayout()
	if err := core.CreateOwnerOnlyDirectory(layout.Root()); err != nil {
		return false, err
	}
	fence, acquired, err := core.TryAcquireFileLock(layout.DaemonStoreFenceLock())
	if err != nil {
		return false, err
	}
	if !acquired {
		return false, nil
	}
	defer dropFileLock(fence)
	return controller.ControllerStoreGuardLockIsFree()
}

// launchAdmission is held by the one client that launches a daemon: its
// unique admission lock. The startup lock remains held for this guard's
// lifetime, through readiness or failure.
type launchAdmission struct {
	id   string
	path string
	lock *core.FileLock
}

func createLaunchAdmission() (*launchAdmission, error) {
	layout := core.CurrentDataLayout()
	directory := layout.DaemonLaunchesDir()
	if err := core.CreateOwnerOnlyDirectory(directory); err != nil {
		return nil, err
	}
	if err := cleanupLaunchFiles(); err != nil {
		return nil, err
	}
	id, err := randomToken()
	if err != nil {
		return nil, err
	}
	path := layout.DaemonLaunchLock(id)
	file, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_RDWR, 0o600)
	if err != nil {
		return nil, l10n.Errorf("create daemon launch lock: %w", err)
	}
	locked, err := core.TryLockFile(file, false)
	if err != nil {
		_ = file.Close()
		return nil, l10n.Errorf("lock daemon launch admission: %w", err)
	}
	if !locked {
		_ = file.Close()
		return nil, l10n.Errorf("lock daemon launch admission: try_lock failed because the operation would block")
	}
	lock := core.NewFileLock(file)
	waiter, err := os.OpenFile(layout.DaemonLaunchWaiterLock(id), os.O_CREATE|os.O_EXCL|os.O_RDWR, 0o600)
	if err != nil {
		dropFileLock(lock)
		return nil, l10n.Errorf("create daemon launch waiter lock: %w", err)
	}
	_ = waiter.Close()
	return &launchAdmission{id: id, path: path, lock: lock}, nil
}

// clear gives up the admission lock and removes its file.
func (a *launchAdmission) clear() error {
	lock := a.lock
	a.lock = nil
	if err := releaseFileLock(lock); err != nil {
		return err
	}
	if err := os.Remove(a.path); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return l10n.Errorf("remove daemon launch lock: %w", err)
	}
	return nil
}

// drop is Rust's Drop: an admission nobody cleared is released and removed.
func (a *launchAdmission) drop() {
	lock := a.lock
	if lock == nil {
		return
	}
	a.lock = nil
	dropFileLock(lock)
	if err := os.Remove(a.path); err != nil && !errors.Is(err, fs.ErrNotExist) {
		slog.Warn("could not remove daemon launch lock", "error", err, "path", a.path)
	}
}

// waitForExitWaiter waits for the exit waiter of launch id to finish.
// Older waiters never locked this file, so they retain the previous stop
// behavior.
func waitForExitWaiter(ctx context.Context, id string, callerCancelled *atomic.Bool) error {
	path := core.CurrentDataLayout().DaemonLaunchWaiterLock(id)
	file, err := os.OpenFile(path, os.O_RDWR, 0)
	if errors.Is(err, fs.ErrNotExist) {
		file = nil
	} else if err != nil {
		return l10n.Errorf("open daemon exit waiter lock: %w", err)
	}
	observation := core.StopObservationExitedWaiterGone
	if file != nil {
		locked, err := core.TryLockFile(file, false)
		switch {
		case err != nil:
			_ = file.Close()
			return l10n.Errorf("lock daemon exit waiter: %w", err)
		case locked:
			if err := releaseFileLock(core.NewFileLock(file)); err != nil {
				return l10n.Errorf("unlock daemon exit waiter: %w", err)
			}
			file = nil
		default:
			observation = core.StopObservationExitedWaiterAlive
		}
	}
	switch core.StopAfterSignal(observation) {
	case core.StopDecisionReportStopped:
		return nil
	case core.StopDecisionWaitForWaiter:
	default:
		panic("waiter observation")
	}
	pid, _ := os.ReadFile(path)
	if waiter := strings.TrimSpace(core.LossyUTF8(pid)); waiter == "" {
		fmt.Fprintln(os.Stderr, l10n.T("waiting for the daemon exit waiter to finish"))
	} else {
		fmt.Fprintln(os.Stderr, l10n.F("waiting for the daemon exit waiter (pid %s) to finish", waiter))
	}
	lock, err := core.AcquireFileLockCancellable(file, func() bool {
		return ctx.Err() != nil || callerCancelled != nil && callerCancelled.Load()
	})
	if err != nil {
		_ = file.Close()
		return err
	}
	return releaseFileLock(lock)
}

// isDaemonNotRunning is Rust's `daemon_not_running(&error).is_some()`.
func isDaemonNotRunning(err error) bool {
	_, stopped := client.DaemonNotRunningOf(err)
	return stopped
}

func clearUnreadableContainerOwner() error {
	path := client.ContainerOwnerPath()
	if err := client.RemoveFile(path); err != nil {
		return l10n.Errorf("remove %s: %w", path, err)
	}
	fmt.Fprintln(os.Stderr, l10n.F("Cleared the unreadable container daemon record in %s.", path))
	return nil
}

func stopPendingContainer(ctx context.Context, startup startLockHeld, record *client.ContainerDaemonRecord, force bool) (bool, error) {
	status := probeContainerDaemon(ctx, record.Runtime, record.ContainerID)
	switch {
	case status.kind == containerDaemonExited && !status.containerRunning:
		// A stopped or absent container cannot start a delayed exec.
		if err := clearContainerOwner(record); err != nil {
			return false, err
		}
		return false, nil
	case (status.kind == containerDaemonRunning || status.kind == containerDaemonExited) && force:
		if err := stopContainer(ctx, record.Runtime, record.ContainerID); err != nil {
			return false, err
		}
		if err := clearContainerOwner(record); err != nil {
			return false, err
		}
		return true, nil
	case status.kind == containerDaemonExited:
		// Keep credentials while the container runs so a delayed exec
		// remains discoverable and any same-target retry reuses the same
		// token.
		return false, nil
	case status.kind == containerDaemonUnknown:
		return false, errors.New(status.reason)
	}
	metadata := pendingContainerMetadata(record)
	return stopDaemon(ctx, startup, &metadata, stopFallbackGraceful, nil)
}

// RestartDaemon stops the running Mjolnir daemon and starts one from this
// client's executable.
//
// The startup lock is held from before the stop until the replacement has
// answered a request. Every client that starts a daemon takes that lock
// first, including clients built before this function existed, so none of
// them can install a daemon of its own in the gap the stop opens. Without
// that, an attached client running an older build wins the gap and the
// restart reports someone else's daemon as the one it was asked for.
func RestartDaemon(ctx context.Context) (RestartedDaemon, error) {
	return restartDaemonCancellable(ctx, &atomic.Bool{})
}

// restartDaemonCancellable is RestartDaemon that ends with
// errDaemonRestartCancelled once the caller sets cancelled, until the
// replacement is launched.
func restartDaemonCancellable(ctx context.Context, cancelled *atomic.Bool) (RestartedDaemon, error) {
	return restartDaemonCancellableWith(ctx, cancelled, hostDaemonLoginEnvironment)
}

func restartDaemonCancellableWith(ctx context.Context, cancelled *atomic.Bool, discover hostLoginDiscovery) (RestartedDaemon, error) {
	if err := core.EnsureMayControlStore(core.CurrentDataLayout().Root(), "restart the Mjolnir daemon"); err != nil {
		return RestartedDaemon{}, err
	}
	// A daemon that cannot read its configuration exits at once. Find that
	// out while the old one still runs.
	if err := ensureConfigLoads(core.ConfigPath(), configChangeRestart); err != nil {
		return RestartedDaemon{}, err
	}
	startup, err := runCancellable(ctx, cancelled, func(ctx context.Context) (*daemonStartGuard, error) {
		return acquireStartGuard(ctx, core.CurrentDataLayout().DaemonStartLock())
	})
	if err != nil {
		return RestartedDaemon{}, err
	}
	defer startup.release()
	held := heldStartLock(startup)
	prepared := &preparedDaemonLaunch{}
	for attempt := 1; attempt <= restartAttempts; attempt++ {
		stoppedExisting := false
		if err := runCancellableStep(ctx, cancelled, func(ctx context.Context) error {
			return prepared.resolve(ctx, discover)
		}); err != nil {
			return RestartedDaemon{}, err
		}
		if _, err := client.ReadMetadataAny(); err != nil && isDaemonNotRunning(err) {
			record, err := client.ReadContainerOwner()
			if err != nil {
				return RestartedDaemon{}, err
			}
			if record != nil {
				if err := runCancellableStep(ctx, cancelled, func(ctx context.Context) error {
					_, err := adoptContainerDaemon(ctx, record)
					return err
				}); err != nil {
					return RestartedDaemon{}, err
				}
			}
		}
		if metadata, err := client.ReadMetadataAny(); err == nil {
			// An explicit restart may replace a build it cannot order, but
			// never a newer one: that is a downgrade, which `mj daemon stop`
			// makes deliberate.
			identity, err := runCancellable(ctx, cancelled, func(ctx context.Context) (client.DaemonIdentity, error) {
				return daemonIdentityOrLegacy(ctx, &metadata), nil
			})
			if err != nil {
				return RestartedDaemon{}, err
			}
			build, err := daemonBuildOf(&metadata, &identity.Placement)
			if err != nil {
				return RestartedDaemon{}, err
			}
			if build.daemonIsNewer() {
				return RestartedDaemon{}, errors.New(daemonBuildNotice(&metadata,
					l10n.T("The daemon's build is newer, so it was not restarted. Run `mj daemon "+
						"restart` from the daemon's build, or run `mj daemon stop` first to "+
						"start this older build instead.")))
			}
			if err := runCancellableStep(ctx, cancelled, func(ctx context.Context) error {
				return ensureContainerOwnerRecorded(ctx, held, &metadata, &identity.Placement)
			}); err != nil {
				return RestartedDaemon{}, err
			}
			if err := checkCancelled(cancelled); err != nil {
				return RestartedDaemon{}, err
			}
			// Keep restart's ability to stop an unresponsive tracked daemon.
			// Clearing an untracked container record requires explicit stop
			// --force.
			if _, err := stopDaemon(ctx, held, &metadata, stopFallbackRestart, cancelled); err != nil {
				return RestartedDaemon{}, err
			}
			stoppedExisting = true
		}
		var launchCancelled *atomic.Bool
		if !stoppedExisting {
			launchCancelled = cancelled
		}
		daemon, err := connectOrStartPrepared(ctx, held, prepared, launchCancelled)
		if err != nil {
			return RestartedDaemon{}, err
		}
		status, err := daemon.Status(ctx)
		if err != nil {
			daemon.Close()
			return RestartedDaemon{}, err
		}
		identity, err := daemon.Identity(ctx)
		daemon.Close()
		if err != nil {
			return RestartedDaemon{}, err
		}
		runsThisBuild, err := daemonRunsThisBuild(&identity)
		if err != nil {
			return RestartedDaemon{}, err
		}
		if runsThisBuild == nil || *runsThisBuild || attempt == restartAttempts {
			return restartVerdict(status.Pid, &identity, runsThisBuild)
		}
	}
	panic("the final attempt always returns a verdict")
}

// restartVerdict turns one build-identity answer into the restart's result.
//
// This is separate from the restart itself so the outcome can be exercised
// without starting daemons. It is also the decision the command used to
// skip: reporting success on a changed process id alone is what let a
// restart announce a daemon running code the caller had just replaced.
func restartVerdict(pid uint32, identity *client.DaemonIdentity, runsThisBuild *bool) (RestartedDaemon, error) {
	if runsThisBuild != nil && !*runsThisBuild {
		daemon := identity.BuildVersion
		if build, err := client.BuildIdentityParse(identity.BuildVersion); err == nil {
			daemon = build.Describe()
		}
		return RestartedDaemon{}, l10n.Errorf("Mjolnir daemon %d runs build %s, not this build (%s). "+
			"Another attached client started it. Close clients from the "+
			"previous build, then run `mj daemon restart` again.",
			pid, daemon, client.ThisBuild().Describe())
	}
	return RestartedDaemon{Pid: pid, RunsThisBuild: runsThisBuild}, nil
}

// startupOutcomeKind is why waiting for a launched daemon stopped.
type startupOutcomeKind int

const (
	// startupOutcomeReady: it answered a request.
	startupOutcomeReady startupOutcomeKind = iota
	// startupOutcomeExited: the launched process is gone.
	startupOutcomeExited
	// startupOutcomeStillStarting: it is still alive but has not answered
	// within startTimeout.
	startupOutcomeStillStarting
)

// startupOutcome is Rust's `StartupOutcome<T>`: ready holds the answer of a
// startupOutcomeReady; lastError and probePending describe a
// startupOutcomeStillStarting.
type startupOutcome[T any] struct {
	kind         startupOutcomeKind
	ready        T
	lastError    error
	probePending bool
	// step is what the daemon last said it was doing, or "".
	step string
}

// waitForReadyDaemon waits for a launched daemon to answer a request.
//
// A daemon that is still alive is still starting: initialization runs
// before it publishes its endpoint, so a slow start is not a failure and the
// wait continues. Only the process leaving, or the hard startTimeout bound,
// ends the wait without a client. notice is called once, startNoticeDelay
// into the wait. step is what the daemon says it is doing, or "": a new step
// is shown at once and starts the bound over, because a daemon that gets on
// with its work is not stuck, however much there is of it.
//
// The probe and the liveness check run beside the clocks, as Rust's
// select! polls them together; ending the wait cancels the context they
// were given, as dropping their futures does. When several branches are
// ready at once the order is Rust's `biased` one: ready, exited, notice,
// timeout. An answer that arrives after the wait ended is closed if it can
// be.
func waitForReadyDaemon[T any](
	ctx context.Context,
	isAlive func(ctx context.Context) bool,
	probe func(ctx context.Context) (T, error),
	notice func(waited time.Duration),
	step func() string,
) startupOutcome[T] {
	started := time.Now()
	waiting, cancel := context.WithCancel(ctx)
	defer cancel()

	// state is the probe's progress, read once when the wait times out.
	var state struct {
		sync.Mutex
		lastError error
		pending   bool
		decided   bool
	}
	ready := make(chan T)
	go func() {
		for {
			state.Lock()
			if state.decided {
				state.Unlock()
				return
			}
			state.pending = true
			state.Unlock()
			value, err := probe(waiting)
			if err == nil {
				select {
				case ready <- value:
				case <-waiting.Done():
					closeIfCloser(value)
				}
				return
			}
			state.Lock()
			if state.decided {
				state.Unlock()
				return
			}
			state.lastError = err
			state.pending = false
			state.Unlock()
			if sleepContext(waiting, client.RetryDelay) != nil {
				return
			}
		}
	}()
	exited := make(chan struct{})
	go func() {
		for {
			if !isAlive(waiting) {
				if waiting.Err() == nil {
					close(exited)
				}
				return
			}
			switch core.LaunchReadiness(core.ReadinessPending) {
			case core.ReadinessDecisionWait:
			default:
				panic("pending readiness")
			}
			if sleepContext(waiting, time.Second) != nil {
				return
			}
		}
	}()
	noticeTimer := time.NewTimer(startNoticeDelay)
	defer noticeTimer.Stop()
	timeout := time.NewTimer(startTimeout)
	defer timeout.Stop()
	noticed := false
	steps := time.NewTicker(startupStepInterval)
	defer steps.Stop()
	lastStep := ""
	// The outcomes go through the readiness machine, which owns what each
	// observation decides.
	ended := func(observation core.Readiness, want core.ReadinessDecision) {
		if core.LaunchReadiness(observation) != want {
			panic("unreachable")
		}
	}
	readyOutcome := func(value T) startupOutcome[T] {
		ended(core.ReadinessReady, core.ReadinessDecisionReady)
		return startupOutcome[T]{kind: startupOutcomeReady, ready: value}
	}
	exitedOutcome := func() startupOutcome[T] {
		ended(core.ReadinessWaiterExited, core.ReadinessDecisionFailed)
		return startupOutcome[T]{kind: startupOutcomeExited}
	}
	stillStarting := func() startupOutcome[T] {
		state.Lock()
		state.decided = true
		outcome := startupOutcome[T]{kind: startupOutcomeStillStarting, lastError: state.lastError, probePending: state.pending, step: lastStep}
		state.Unlock()
		ended(core.ReadinessDeadlineExpired, core.ReadinessDecisionFailed)
		return outcome
	}
	for {
		// biased: a ready answer wins over an exit, an exit over the clocks.
		select {
		case value := <-ready:
			return readyOutcome(value)
		default:
		}
		select {
		case <-exited:
			return exitedOutcome()
		default:
		}
		if !noticed {
			select {
			case <-noticeTimer.C:
				noticed = true
				notice(time.Since(started))
				continue
			default:
			}
		}
		select {
		case <-timeout.C:
			return stillStarting()
		default:
		}
		noticeChannel := noticeTimer.C
		if noticed {
			noticeChannel = nil
		}
		select {
		case value := <-ready:
			return readyOutcome(value)
		case <-exited:
			return exitedOutcome()
		case <-noticeChannel:
			noticed = true
			notice(time.Since(started))
		case <-steps.C:
			if now := step(); now != lastStep {
				lastStep = now
				timeout.Reset(startTimeout)
				if now != "" {
					noticed = true
					startupNotice(now)
				}
			}
		case <-timeout.C:
			// The other branches are checked again first: a probe that
			// answered at the bound still wins.
			select {
			case value := <-ready:
				return readyOutcome(value)
			case <-exited:
				return exitedOutcome()
			default:
			}
			return stillStarting()
		case <-ctx.Done():
			return stillStarting()
		}
	}
}

// closeIfCloser drops a value the way Rust drops an abandoned future's
// result: a connection is closed.
func closeIfCloser(value any) {
	if closer, ok := value.(interface{ Close() }); ok {
		closer.Close()
	}
}

// launchedDaemon is the daemon this client launched and where its log stood
// at launch.
type launchedDaemon struct {
	pid         uint32
	logOffset   uint64
	container   *containerLaunch
	serviceUnit *daemonServiceUnit
	// servicePIDUnknown: systemd may run the waiter service, but its main
	// PID is unknown, so readiness keeps waiting.
	servicePIDUnknown bool
	// launchID names this launch's admission, waiter lock and exit record;
	// nil for a container daemon.
	launchID *string
	// startedAt is when the launch began; nil for a container daemon.
	startedAt *time.Time
	// priorDaemonLogs are the daemon logs that existed before the launch,
	// which never belong to it.
	priorDaemonLogs map[string]struct{}
}

// daemonServiceUnit is the transient user service that runs a session
// client's daemon waiter, with the environment that controls it.
type daemonServiceUnit struct {
	unit        string
	runtimeDir  string
	environment map[string]string
}

// label names the launched daemon in the log, in English; describe names it
// for a person.
func (d *launchedDaemon) label() string {
	if d.container != nil {
		return "container " + d.container.containerName
	}
	if d.servicePIDUnknown {
		if d.serviceUnit != nil {
			return fmt.Sprintf("(waiter unit %s, PID unknown)", d.serviceUnit.unit)
		}
		return "(waiter PID unknown)"
	}
	return fmt.Sprintf("(waiter PID %d)", d.pid)
}

// describe is label as a person reads it.
func (d *launchedDaemon) describe() string {
	if d.container != nil {
		return l10n.F("container %s", d.container.containerName)
	}
	if d.servicePIDUnknown {
		if d.serviceUnit != nil {
			return l10n.F("(waiter unit %s, PID unknown)", d.serviceUnit.unit)
		}
		return l10n.T("(waiter PID unknown)")
	}
	return l10n.F("(waiter PID %d)", d.pid)
}

func (d *launchedDaemon) isAlive(ctx context.Context) bool {
	if d.container != nil {
		return containerDaemonMayBeAlive(ctx, d.container.runtime, d.container.containerID)
	}
	if d.servicePIDUnknown {
		if runtime.GOOS == "linux" && d.serviceUnit != nil {
			unit, environment := d.serviceUnit.unit, maps.Clone(d.serviceUnit.environment)
			type checked struct {
				state *bool
				err   error
			}
			result, joinErr := core.SpawnBlocking(func() checked {
				state, err := queryServiceState(environment, unit)
				return checked{state, err}
			}).Join(ctx)
			switch {
			case joinErr != nil:
				slog.Warn("daemon waiter service recheck failed", "error", joinErr)
				return true
			case result.err != nil:
				slog.Warn("could not recheck daemon waiter service", "error", result.err)
				return true
			}
			return result.state == nil || *result.state
		}
		return true
	}
	return client.ProcessIsAlive(d.pid)
}

func (d *launchedDaemon) stopFailedService(ctx context.Context) {
	if runtime.GOOS != "linux" || d.serviceUnit == nil {
		return
	}
	unit, environment := d.serviceUnit.unit, maps.Clone(d.serviceUnit.environment)
	err, joinErr := core.SpawnBlocking(func() error {
		state, err := runSystemdCommand(userSystemctl(environment, "--user", "show", "--value", "--property=LoadState", unit), systemdQueryTimeout, "systemd command")
		if err != nil {
			return err
		}
		if state.Status == nil {
			return errors.New("query service load state timed out") //l10n:ignore only logged
		}
		if !state.Status.Success() {
			return fmt.Errorf("query service load state: %s", core.LossyUTF8(state.Stderr)) //l10n:ignore only logged
		}
		switch loadState := strings.TrimSpace(core.LossyUTF8(state.Stdout)); loadState {
		case "not-found":
			return nil
		case "loaded":
		default:
			return fmt.Errorf("unknown service load state %q", loadState) //l10n:ignore only logged
		}
		output, err := runSystemdCommand(userSystemctl(environment, "--user", "stop", unit), systemdQueryTimeout, "systemd command")
		if err != nil {
			return err
		}
		if output.Status == nil {
			return errors.New("stop service timed out") //l10n:ignore only logged
		}
		if !output.Status.Success() {
			return fmt.Errorf("stop service: %s", core.LossyUTF8(output.Stderr)) //l10n:ignore only logged
		}
		return nil
	}).Join(ctx)
	switch {
	case joinErr != nil:
		slog.Warn("failed daemon waiter service stop task failed", "error", joinErr)
	case err != nil:
		slog.Warn("could not stop failed daemon waiter service", "error", err)
	}
}

// outputSinceLaunch includes process diagnostics and detached stderr, and
// names where they came from. Failures before logger initialization have
// only stderr; later failures also have a process log.
func (d *launchedDaemon) outputSinceLaunch(ctx context.Context, logPath string) (path string, output string) {
	if d.container != nil {
		program, ok := d.container.runtime.Engine()
		if !ok {
			panic("a daemon container has an engine")
		}
		log := containerLogTail(ctx, program, d.container.containerID)
		return l10n.F("container %s", d.container.containerName), log
	}
	path, output, err := func() (string, string, error) {
		directory := filepath.Dir(logPath)
		if directory == logPath {
			return "", "", errors.New("daemon stderr path has no parent") //l10n:ignore invariant: the daemon log always has a directory
		}
		diagnostics, exit, err := launchDiagnostics(directory, d.launchID, d.pid, d.startedAt, d.priorDaemonLogs)
		if err != nil {
			return "", "", err
		}
		var output strings.Builder
		if diagnostics != nil {
			tail, err := launchLogTail(*diagnostics, 0)
			if err != nil {
				return "", "", err
			}
			output.WriteString(tail)
		}
		stderr, err := launchLogTail(logPath, d.logOffset)
		if err != nil {
			return "", "", err
		}
		if stderr != "" {
			if output.Len() > 0 {
				output.WriteString("\n" + l10n.T("Daemon stderr:") + "\n")
			}
			output.WriteString(stderr)
		}
		if exit != nil {
			if output.Len() > 0 {
				output.WriteString("\n")
			}
			output.WriteString(core.FormatExitReason(exit))
		}
		path := logPath
		if diagnostics != nil {
			path = *diagnostics
		}
		return path, output.String(), nil
	}()
	if err != nil {
		slog.Warn("could not read the daemon logs after a failed launch", "error", err)
		return logPath, l10n.F("could not read daemon logs: %s", err)
	}
	return path, output
}

func (d *launchedDaemon) failure(reason, output, logPath string) error {
	var inner error
	if output == "" {
		inner = l10n.Errorf("%s; it wrote nothing to %s", reason, logPath)
	} else {
		inner = l10n.Errorf("%s; it reported:\n%s", reason, output)
	}
	return l10n.Errorf("start Mjolnir daemon; details are in %s: %w", logPath, inner)
}

// launchDiagnostics finds the launched daemon's diagnostic log (nil when it
// has none yet) and, for a daemon that already exited, its exit record. A
// launch with an ID owns its exit record, launch sidecar and the log they
// name; only logs written since startedAt and not in priorDaemonLogs can
// belong to a launch that has to be found by PID.
func launchDiagnostics(directory string, launchID *string, pid uint32, startedAt *time.Time, priorDaemonLogs map[string]struct{}) (*string, *core.DaemonExitRecord, error) {
	daemonLogPath := func(directory string, pid uint32) (*string, error) {
		path, found, err := client.DaemonLogPathSince(directory, pid, startedAt, priorDaemonLogs)
		if err != nil || !found {
			return nil, err
		}
		return &path, nil
	}
	recordedLog := func(name *string, pid uint32) (*string, error) {
		if name == nil {
			return daemonLogPath(directory, pid)
		}
		if path, found := client.NamedDaemonLog(directory, *name); found {
			return &path, nil
		}
		return nil, nil
	}

	if launchID != nil {
		id := *launchID
		path, err := core.DaemonLaunchExitRecordPath(core.DaemonExitsDir(directory), id)
		if err != nil {
			return nil, nil, err
		}
		if record, err := core.ReadDaemonExitRecord(path); err == nil && record.LaunchID != nil && *record.LaunchID == id {
			log, err := recordedLog(record.LogFile, record.Pid)
			if err != nil {
				return nil, nil, err
			}
			return log, &record, nil
		}
		if bytes, err := os.ReadFile(core.DataLayoutAt(directory).DaemonLaunchSidecar()); err == nil {
			var launch core.DaemonLaunch
			if err := json.Unmarshal(bytes, &launch); err == nil && launch.LaunchID == id {
				log, err := recordedLog(launch.LogFile, launch.Pid)
				if err != nil {
					return nil, nil, err
				}
				return log, nil, nil
			}
		}
	}
	if pid == 0 {
		return nil, nil, nil
	}
	if launchID == nil {
		path, err := daemonLogPath(directory, pid)
		if err != nil {
			return nil, nil, err
		}
		if path != nil {
			return path, nil, nil
		}
		// Legacy records link the waiter PID to the daemon's log filename.
		if entries, err := os.ReadDir(core.DaemonExitsDir(directory)); err == nil {
			for _, entry := range entries {
				name := entry.Name()
				if filepath.Ext(name) != ".json" || strings.HasPrefix(name, ".") || !entry.Type().IsRegular() {
					continue
				}
				record, err := core.ReadDaemonExitRecord(filepath.Join(core.DaemonExitsDir(directory), name))
				if err != nil || record.WaiterPid == nil || *record.WaiterPid != pid {
					continue
				}
				log, err := recordedLog(record.LogFile, record.Pid)
				if err != nil {
					return nil, nil, err
				}
				return log, &record, nil
			}
		}
	}
	// A launch that is still starting has a child process and no exit
	// record.
	for _, child := range childProcessIDs(pid) {
		path, err := daemonLogPath(directory, child)
		if err != nil {
			return nil, nil, err
		}
		if path != nil {
			return path, nil, nil
		}
	}
	return nil, nil, nil
}

// launchLogTail is the last 20 non-blank lines of the at most 64 KiB written
// to path after offset.
func launchLogTail(path string, offset uint64) (string, error) {
	file, err := os.Open(path)
	if err != nil {
		return "", l10n.Errorf("open daemon log %s: %w", path, err)
	}
	defer file.Close() //nolint:errcheck // read-only handle
	info, err := file.Stat()
	if err != nil {
		return "", err
	}
	// Keep both memory and failure messages bounded during a noisy startup.
	const limit = 64 * 1024
	size := uint64(info.Size())
	start := offset
	if size > limit && size-limit > start {
		start = size - limit
	}
	if _, err := file.Seek(int64(start), io.SeekStart); err != nil {
		return "", err
	}
	appended, err := io.ReadAll(io.LimitReader(file, limit))
	if err != nil {
		return "", err
	}
	var lines []string
	for _, line := range rustLines(core.LossyUTF8(appended)) {
		if strings.TrimSpace(line) != "" {
			lines = append(lines, line)
		}
	}
	return strings.Join(lines[max(len(lines)-20, 0):], "\n"), nil
}

// daemonLaunchExecutable is the running executable: `/proc/self/exe` on
// Linux, because the pathname can disappear on upgrade and executing the
// running inode keeps the daemon on this client's protocol.
func daemonLaunchExecutable() (string, error) {
	if runtime.GOOS == "linux" {
		return "/proc/self/exe", nil
	}
	executable, err := os.Executable()
	if err != nil {
		return "", l10n.Errorf("find current mj executable: %w", err)
	}
	return executable, nil
}

// developmentDaemonRefresh is Rust's `DEVELOPMENT_DAEMON_REFRESH`
// OnceCell (Linux and macOS): the refresh runs until it once succeeds.
var developmentDaemonRefresh struct {
	mu   sync.Mutex
	done bool
}

// developmentWorkersChangedSince (Linux and macOS) is whether a local
// development worker binary changed after started.
func developmentWorkersChangedSince(
	started time.Time,
	resolve func(arch string) (workerstaging.WorkerBinaryAvailability, error),
) (bool, error) {
	for _, arch := range []string{"aarch64", "x86_64"} {
		availability, err := resolve(arch)
		if err != nil {
			slog.Debug("development worker source is unavailable", "arch", arch, "error", err)
			continue
		}
		local, ok := availability.(workerstaging.WorkerBinaryAvailabilityLocal)
		if !ok {
			continue
		}
		info, err := os.Stat(local.Path)
		if err != nil {
			return false, l10n.Errorf("inspect development worker %s: %w", local.Path, err)
		}
		if info.ModTime().After(started) {
			return true, nil
		}
	}
	return false, nil
}

func maybeReplaceStaleDevelopmentDaemon(ctx context.Context, startup startLockHeld, prepared *preparedDaemonLaunch, cancelled **atomic.Bool) error {
	if _, set := os.LookupEnv(devRestartStaleDaemonEnv); !set {
		return nil
	}
	if runtime.GOOS != "linux" && runtime.GOOS != "darwin" {
		return nil
	}
	developmentDaemonRefresh.mu.Lock()
	defer developmentDaemonRefresh.mu.Unlock()
	if developmentDaemonRefresh.done {
		return nil
	}
	err := func() error {
		metadata, err := client.ReadMetadataAny()
		if err != nil {
			return nil
		}
		if client.EnsureSupportedDaemonProtocol(metadata) != nil {
			return nil
		}
		// The variable makes this client authoritative over stale builds,
		// not over newer ones. Ordinary startup explains the kept daemon.
		identity, err := runCancellable(ctx, *cancelled, func(ctx context.Context) (client.DaemonIdentity, error) {
			return daemonIdentityOrLegacy(ctx, &metadata), nil
		})
		if err != nil {
			return err
		}
		build, err := daemonBuildOf(&metadata, &identity.Placement)
		if err != nil {
			return err
		}
		if build.daemonIsNewer() {
			return nil
		}
		started, err := time.Parse(time.RFC3339Nano, metadata.StartedAt)
		if err != nil {
			return l10n.Errorf("parse development daemon start time: %w", err)
		}
		stale, err := runCancellable(ctx, *cancelled, func(context.Context) (bool, error) {
			runs, err := daemonRunsThisBuild(&identity)
			if err != nil {
				return false, err
			}
			if runs != nil && !*runs {
				return true, nil
			}
			return developmentWorkersChangedSince(started, workerstaging.WorkerBinaryPrerequisiteForArch)
		})
		if err != nil {
			return err
		}
		if !stale {
			return nil
		}
		startupNotice(l10n.F("Mjolnir daemon %d is using an older development build; restarting it.", metadata.Pid))
		if err := checkCancelled(*cancelled); err != nil {
			return err
		}
		*cancelled = nil
		return replaceDaemon(ctx, startup, &metadata, &identity.Placement, prepared)
	}()
	if err != nil {
		return err
	}
	developmentDaemonRefresh.done = true
	return nil
}

// replaceDaemon hands the daemon off to this build. Automatic upgrades have
// no authority to cancel work, even when a daemon is slow or temporarily
// unreachable. Explicit restart uses stopDaemon.
func replaceDaemon(ctx context.Context, startup startLockHeld, metadata *client.DaemonMetadata, placement *client.DaemonPlacement, prepared *preparedDaemonLaunch) error {
	return replaceDaemonWithResolver(ctx, startup, metadata, placement, prepared, hostDaemonLoginEnvironment)
}

func replaceDaemonWithResolver(ctx context.Context, startup startLockHeld, metadata *client.DaemonMetadata, placement *client.DaemonPlacement, prepared *preparedDaemonLaunch, discover hostLoginDiscovery) error {
	if err := core.EnsureMayControlStore(core.CurrentDataLayout().Root(),
		fmt.Sprintf("replace Mjolnir daemon %d (build %s)", metadata.Pid, metadata.BuildVersion)); err != nil {
		return err
	}
	if err := ensureConfigLoads(core.ConfigPath(), configChangeReplace); err != nil {
		return err
	}
	if err := prepared.resolve(ctx, discover); err != nil {
		return err
	}
	if err := ensureContainerOwnerRecorded(ctx, startup, metadata, placement); err != nil {
		return err
	}
	// The replacement daemon pins this build's worker sources before it can
	// serve; for a new build that is seconds of copying and hashing. Do it
	// while the old daemon drains, and wait for it before the launch so the
	// two never hash the same files at once.
	type warmed struct {
		err  error
		took time.Duration
	}
	warming := core.SpawnBlocking(func() warmed {
		started := time.Now()
		err := workerstaging.WarmWorkerBinarySources()
		return warmed{err: err, took: time.Since(started)}
	})
	handedOff := handOffDaemon(ctx, metadata)
	result, err := warming.Join(context.Background())
	switch {
	case err != nil:
		slog.Warn("worker source pinning task failed", "error", err)
	// Startup pins the sources again and reports its own failure; this one
	// only says the head start was lost.
	case result.err != nil:
		slog.Warn("could not pin this build's worker sources during the handoff", "error", result.err.Error())
	case result.took >= loggedPhase:
		slog.Info("pinned this build's worker sources during the handoff", "duration_ms", result.took.Milliseconds())
	}
	return handedOff
}

// handOffDaemon asks the daemon to hand off and follows it until it exits.
func handOffDaemon(ctx context.Context, metadata *client.DaemonMetadata, dials ...daemonDialFunc) error {
	asked := time.Now()
	slog.Info("asking the daemon to hand off to this build", "pid", metadata.Pid, "build", metadata.BuildVersion)
	outcome, err := askForHandoff(ctx, metadata, dials...)
	if err != nil {
		return err
	}
	slog.Info("daemon handoff admission finished",
		"pid", metadata.Pid, "waited_ms", time.Since(asked).Milliseconds(), "outcome", outcome.String())
	switch outcome {
	case handoffAskAccepted:
		if err := waitForDaemonRelease(ctx, metadata, client.StopTimeout); err != nil {
			return l10n.Errorf("the daemon accepted the handoff but did not exit: %w", err)
		}
	case handoffAskGone:
		if metadata.Pid == 0 {
			return clearExitedDaemon(metadata)
		}
	case handoffAskReplaced:
	}
	return nil
}

type handoffAskOutcome int

const (
	handoffAskAccepted handoffAskOutcome = iota
	handoffAskGone
	handoffAskReplaced
)

// String is Rust's Debug, which the handoff log records.
func (o handoffAskOutcome) String() string { //l10n:ignore debug form for logs and test failures
	switch o {
	case handoffAskAccepted:
		return "Accepted"
	case handoffAskGone:
		return "Gone"
	case handoffAskReplaced:
		return "Replaced"
	}
	return fmt.Sprintf("handoffAskOutcome(%d)", int(o))
}

const (
	handoffAskInterval = 250 * time.Millisecond
	blockerPrewarmLead = time.Second
)

func askPrepareUpgrade(ctx context.Context, metadata *client.DaemonMetadata, dials ...daemonDialFunc) (client.DaemonReply, error) {
	daemon, err := daemonDial(dials)(ctx, *metadata)
	if err != nil {
		return nil, err
	}
	defer daemon.Close()
	return daemon.RequestSingle(ctx, client.DaemonActionPrepareUpgrade{})
}

func askForHandoff(ctx context.Context, owner *client.DaemonMetadata, dials ...daemonDialFunc) (handoffAskOutcome, error) {
	// The askers below can still be running when this returns: they end at
	// their next look at the cancelled context. They read a copy this call
	// owns, never the caller's record, which the caller is free to change
	// once the call is over.
	snapshot := *owner
	metadata := &snapshot
	waiting, cancel := context.WithCancel(ctx)
	defer cancel()
	type answer struct {
		outcome handoffAskOutcome
		err     error
	}
	asked := make(chan answer, 1)
	observed := make(chan answer, 1)
	go func() {
		for {
			reply, err := askPrepareUpgrade(waiting, metadata, dials...)
			if waiting.Err() != nil {
				return
			}
			if err == nil {
				switch reply.(type) {
				case client.DaemonReplyDone:
					asked <- answer{outcome: handoffAskAccepted}
					return
				case client.DaemonReplyUpgradePending:
				default:
					asked <- answer{err: l10n.Errorf("unexpected upgrade admission reply %s", client.DaemonReplyDebug(reply))}
					return
				}
			} else {
				// PrepareUpgrade is idempotent on the daemon. A transient
				// connect or transport error may reflect concurrent
				// teardown before the store lock drops; keep retrying while
				// the owner is watched for replacement or exit.
				slog.Debug("automatic upgrade cannot establish safe handoff yet", "error", err)
			}
			if sleepContext(waiting, handoffAskInterval) != nil {
				return
			}
		}
	}()
	go func() {
		for {
			outcome, changed, err := handoffOwnerChange(waiting, metadata)
			if waiting.Err() != nil {
				return
			}
			if err != nil {
				observed <- answer{err: err}
				return
			}
			if changed {
				observed <- answer{outcome: outcome}
				return
			}
			if sleepContext(waiting, handoffAskInterval) != nil {
				return
			}
		}
	}()
	go func() {
		blockers := &pendingBlockers{}
		defer blockers.close()
		query := func(ctx context.Context) []string { return upgradeBlockers(ctx, metadata, dials...) }
		prewarm := startNoticeDelay - blockerPrewarmLead
		if sleepContext(waiting, prewarm) != nil {
			return
		}
		blockers.ensureStarted(waiting, query)
		if sleepContext(waiting, startNoticeDelay-prewarm) != nil {
			return
		}
		for {
			startupNotice(upgradeWaitNotice(blockers.refresh(waiting, query)))
			if sleepContext(waiting, startupNoticeInterval()) != nil {
				return
			}
		}
	}()
	// biased: the admission answer wins over an owner change seen at once.
	var result answer
	select {
	case result = <-asked:
	case result = <-observed:
		select {
		case result = <-asked:
		default:
		}
	case <-ctx.Done():
		return 0, ctx.Err()
	}
	return result.outcome, result.err
}

// handoffOwnerChange is how the store's owner changed (false: it did not).
func handoffOwnerChange(ctx context.Context, metadata *client.DaemonMetadata) (handoffAskOutcome, bool, error) {
	release, err := probeDaemonRelease(ctx, metadata)
	if err != nil {
		return 0, false, err
	}
	switch release.kind {
	case daemonReleaseReplaced:
		return handoffAskReplaced, true, nil
	case daemonReleaseExited:
		return handoffAskGone, true, nil
	case daemonReleaseStillOwned:
		return 0, false, nil
	case daemonReleaseUnknown:
		return 0, false, errors.New(release.reason)
	}
	panic(fmt.Sprintf("unclassified daemon release %v", release.kind))
}

// clearExitedDaemon removes the exited daemon's records. The caller holds
// the startup lock across the compare and removal.
func clearExitedDaemon(metadata *client.DaemonMetadata) error {
	var owner *client.ContainerDaemonRecord
	if metadata.Pid == 0 {
		var err error
		if owner, err = matchingContainerOwner(metadata); err != nil {
			return err
		}
	}
	if owner != nil {
		if err := removeContainerAPIEndpoint(owner); err != nil {
			return err
		}
	}
	if _, err := removeMatchingMetadata(metadata); err != nil {
		return err
	}
	if owner != nil {
		return client.RemoveContainerOwnerIfMatching(owner.Address, owner.Token)
	}
	return nil
}

// removeContainerAPIEndpoint removes the api-endpoint.json record's
// container daemon published, leaving another owner's alone.
func removeContainerAPIEndpoint(record *client.ContainerDaemonRecord) error {
	if record.APIAddress == nil || record.APIToken == nil {
		return nil
	}
	address, token := *record.APIAddress, *record.APIToken
	return client.RemoveAPIEndpointIfMatching(func(endpoint *client.APIEndpointMetadata) bool {
		return endpoint.Pid == 0 && endpoint.Address == address && endpoint.Token == token
	})
}

func clearContainerOwner(record *client.ContainerDaemonRecord) error {
	if err := removeContainerAPIEndpoint(record); err != nil {
		return err
	}
	return client.RemoveContainerOwnerIfMatching(record.Address, record.Token)
}

func removeMatchingMetadata(previous *client.DaemonMetadata) (bool, error) {
	current, err := client.ReadMetadataAny()
	if err != nil || !sameDaemonEndpoint(&current, previous) {
		return false, nil
	}
	path := client.MetadataPath()
	switch err := client.RemoveFile(path); {
	case err == nil:
		return true, nil
	case errors.Is(err, fs.ErrNotExist):
		return false, nil
	default:
		return false, l10n.Errorf("remove %s: %w", path, err)
	}
}

func waitForDaemonRelease(ctx context.Context, metadata *client.DaemonMetadata, timeout time.Duration) error {
	timed, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	elapsed := func() error {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return l10n.Errorf("could not verify release of the Mjolnir daemon at %s within %ds: deadline has elapsed",
			metadata.Address, int64(timeout/time.Second))
	}
	exited := false
	for done := false; !done; {
		release, err := probeDaemonRelease(timed, metadata)
		if timed.Err() != nil {
			return elapsed()
		}
		if err != nil {
			return err
		}
		switch release.kind {
		case daemonReleaseReplaced:
			done = true
		case daemonReleaseExited:
			exited, done = true, true
		case daemonReleaseUnknown:
			return errors.New(release.reason)
		case daemonReleaseStillOwned:
			if sleepContext(timed, client.RetryDelay) != nil {
				return elapsed()
			}
		}
	}
	if exited && metadata.Pid == 0 {
		return clearExitedDaemon(metadata)
	}
	return nil
}

// upgradeWaitNotice is the line shown while an automatic upgrade waits for
// the old daemon (blockers nil when the daemon named none).
func upgradeWaitNotice(blockers []string) string {
	if blockers != nil {
		return l10n.F("Mjolnir upgrade is waiting for: %s; existing sessions remain available.", strings.Join(blockers, ", "))
	}
	return l10n.T("Mjolnir upgrade is waiting for ongoing work; existing sessions remain available.")
}

// pendingBlockers is a background observation scoped to one wait for the
// startup lock or handoff. close (Rust's Drop) abandons a query still
// running.
type pendingBlockers struct {
	task   *core.JoinHandle[[]string]
	cancel context.CancelFunc
	// latest is the last answer; nil when there is none.
	latest []string
}

func (b *pendingBlockers) ensureStarted(ctx context.Context, query func(ctx context.Context) []string) {
	if b.task != nil {
		return
	}
	queryCtx, cancel := context.WithCancel(ctx)
	b.cancel = cancel
	b.task = core.Spawn(func() []string { return query(queryCtx) })
}

func (b *pendingBlockers) refresh(ctx context.Context, query func(ctx context.Context) []string) []string {
	if b.task != nil {
		select {
		case <-b.task.Done():
			labels, err := b.task.Join(context.Background())
			if err != nil {
				slog.Warn("daemon upgrade blockers query failed", "error", err)
				labels = nil
			}
			b.latest = labels
			b.cancel()
			b.task, b.cancel = nil, nil
		default:
		}
	}
	b.ensureStarted(ctx, query)
	return b.latest
}

func (b *pendingBlockers) close() {
	if b.cancel != nil {
		b.cancel()
	}
}

// upgradeBlockers asks the daemon what holds its handoff open. Older
// daemons close the connection for an unknown action. With no labels (nil),
// the wait notice describes the handoff without naming any specific work.
func upgradeBlockers(ctx context.Context, metadata *client.DaemonMetadata, dials ...daemonDialFunc) []string {
	daemon, err := daemonDial(dials)(ctx, *metadata)
	if err != nil {
		return nil
	}
	defer daemon.Close()
	reply, err := daemon.RequestSingle(ctx, client.DaemonActionUpgradeBlockers{})
	if err != nil {
		return nil
	}
	if blockers, ok := reply.(client.DaemonReplyUpgradeBlockers); ok && len(blockers.Blockers) > 0 {
		return blockers.Blockers
	}
	return nil
}

func ensureContainerOwnerRecorded(ctx context.Context, startup startLockHeld, metadata *client.DaemonMetadata, placement *client.DaemonPlacement) error {
	if metadata.Pid != 0 {
		return nil
	}
	err := func() error {
		record, err := matchingContainerOwner(metadata)
		if err != nil {
			return err
		}
		if record != nil {
			return nil
		}
		name, inContainer := placement.Container()
		if !inContainer || placement.Runtime == nil {
			return errors.New(missingContainerOwnerReason(nil))
		}
		runtime := *placement.Runtime
		containerID, found, err := resolveContainerID(ctx, runtime, name)
		if err != nil {
			return err
		}
		if !found {
			return l10n.Errorf("container %s was not listed by the engine", name)
		}
		protocol := metadata.ProtocolVersion
		return client.WriteContainerOwner(&client.ContainerDaemonRecord{
			Schema:          client.ContainerOwnerSchema,
			ProtocolVersion: &protocol,
			Runtime:         runtime,
			ContainerID:     containerID,
			ContainerName:   name,
			Address:         metadata.Address,
			Token:           metadata.Token,
			StartedAt:       metadata.StartedAt,
		})
	}()
	if err != nil {
		return l10n.Errorf("The daemon was left running because its container owner record could not be established: %w", err)
	}
	return nil
}

type stopFallback int

const (
	stopFallbackGraceful stopFallback = iota
	stopFallbackForce
	stopFallbackRestart
)

// daemonConfiguredForContainer reports whether the configured daemon runs in
// a container, whose store lives in the container's volume rather than in
// this data directory.
func daemonConfiguredForContainer(ctx context.Context) bool {
	daemon, err := loadDaemonConfig(ctx)
	if err != nil {
		return false
	}
	_, engine := daemon.Runtime.Engine()
	return engine
}

// readStoreFence is the fence on this data directory's store, read without
// creating or migrating anything.
func readStoreFence() (*store.StoreFenceRecord, error) {
	return store.ReadConfiguredStoreFence()
}

// ensureStoreNotFenced refuses with core.StoreFenced when the store is
// fenced.
func ensureStoreNotFenced() error {
	fence, err := readStoreFence()
	if err != nil {
		return err
	}
	if fence != nil {
		return fence.Refusal(core.CurrentDataLayout().Root())
	}
	return nil
}

// fencedStore is what `mj daemon fence` did.
type fencedStore struct {
	fence         store.StoreFenceRecord
	replaced      *store.StoreFenceRecord
	stoppedDaemon bool
}

// fenceStore stops the daemon and marks the store so no daemon starts on it.
//
// The startup lock is held from before the stop until the fence row is
// written. Every client that starts a daemon takes that lock first, so none
// can start one in the gap between the stop and the fence: the gap does not
// exist, rather than being narrow. A client that waited for the lock then
// reads the fence and refuses instead of spawning.
func fenceStore(ctx context.Context, destination string, note *string) (fencedStore, error) {
	if err := core.EnsureMayControlStore(core.CurrentDataLayout().Root(), "fence the Mjolnir store"); err != nil {
		return fencedStore{}, err
	}
	// Checked here, before the daemon is stopped, so a bad argument changes
	// nothing.
	if strings.TrimSpace(destination) == "" {
		return fencedStore{}, l10n.Errorf("`mj daemon fence --to` needs a destination, such as the new host's name")
	}
	if daemonConfiguredForContainer(ctx) {
		return fencedStore{}, l10n.Errorf("this instance runs its daemon in a container, so its store is in the container's volume " +
			"and `mj daemon fence` cannot mark it")
	}
	startup, err := acquireStartGuard(ctx, core.CurrentDataLayout().DaemonStartLock())
	if err != nil {
		return fencedStore{}, err
	}
	defer startup.release()
	stoppedDaemon, err := stopInstanceHolding(ctx, startup, false)
	if err != nil {
		return fencedStore{}, err
	}
	// The daemon has released the store; hold it while the row is written.
	guard, err := controller.ControllerStoreGuardAcquire()
	if err != nil {
		return fencedStore{}, err
	}
	defer guard.Drop()
	fence, replaced, err := store.FenceConfiguredStore(destination, note)
	if err != nil {
		return fencedStore{}, err
	}
	return fencedStore{fence: fence, replaced: replaced, stoppedDaemon: stoppedDaemon}, nil
}

// unfenceStore removes the fence, under the same locks as fenceStore. It
// starts no daemon. It returns the fence that was removed, or nil if the
// store was not fenced (in which case nothing is opened for writing).
func unfenceStore(ctx context.Context) (*store.StoreFenceRecord, error) {
	if err := core.EnsureMayControlStore(core.CurrentDataLayout().Root(), "unfence the Mjolnir store"); err != nil {
		return nil, err
	}
	startup, err := acquireStartGuard(ctx, core.CurrentDataLayout().DaemonStartLock())
	if err != nil {
		return nil, err
	}
	defer startup.release()
	fence, err := store.ReadConfiguredStoreFence()
	if err != nil || fence == nil {
		return nil, err
	}
	guard, err := controller.ControllerStoreGuardAcquire()
	if err != nil {
		return nil, err
	}
	defer guard.Drop()
	return store.UnfenceConfiguredStore()
}

func stopDaemon(ctx context.Context, startup startLockHeld, metadata *client.DaemonMetadata, fallback stopFallback, cancelled *atomic.Bool) (bool, error) {
	if err := checkCancelled(cancelled); err != nil {
		return false, err
	}
	if metadata.Pid == 0 {
		return stopDaemonInner(ctx, startup, metadata, fallback)
	}
	launch, err := runCancellable(ctx, cancelled, func(ctx context.Context) (launchIdentityAnswer, error) {
		return askLaunchIdentity(ctx, metadata), nil
	})
	if err != nil {
		return false, err
	}
	if err := checkCancelled(cancelled); err != nil {
		return false, err
	}
	stopped, result := stopDaemonInner(ctx, startup, metadata, fallback)
	if fallback == stopFallbackGraceful && result != nil {
		return stopped, result
	}
	if result == nil {
		waiting, cancelWaiting := context.WithTimeout(ctx, client.StopTimeout)
		for hostPIDOf(metadata) != hostPIDNotDaemon && sleepContext(waiting, client.RetryDelay) == nil {
		}
		cancelWaiting()
	}
	if hostPIDOf(metadata) != hostPIDNotDaemon {
		switch core.StopAfterSignal(core.StopObservationStillRunning) {
		case core.StopDecisionReportStillRunning:
			if result != nil {
				return false, l10n.Errorf("daemon process %d is still running: %w", metadata.Pid, result)
			}
			return false, l10n.Errorf("daemon process %d is still running", metadata.Pid)
		default:
			panic("unreachable")
		}
	}
	if result != nil {
		return false, result
	}
	if launch.answered && launch.id != nil {
		if err := waitForExitWaiter(ctx, *launch.id, cancelled); err != nil {
			return false, err
		}
	} else if stopped {
		observation := core.StopObservationExitedWaiterGone
		if !launch.answered {
			observation = core.StopObservationExitedWithoutLaunch
		}
		switch core.StopAfterSignal(observation) {
		case core.StopDecisionReportStoppedUnconfirmed:
			fmt.Fprintln(os.Stderr, l10n.T("daemon stopped; its exit waiter could not be confirmed"))
		case core.StopDecisionReportStopped:
		default:
			panic("daemon exit observation")
		}
	}
	return stopped, nil
}

// stopInstanceAndServer is stopInstance for a person who wants nothing left
// running: a daemon that was killed left its private database server behind.
func stopInstanceAndServer(ctx context.Context, force bool) (bool, error) {
	stopped, err := stopInstance(ctx, force)
	if err != nil {
		return stopped, err
	}
	return stopped, pglocal.StopUnused(ctx, core.CurrentDataLayout().Root())
}

// launchIdentityAnswer is a daemon's answer to LaunchIdentity: not answered
// at all (Rust `None`), or answered with its launch ID or none (`Some`).
type launchIdentityAnswer struct {
	answered bool
	id       *string
}

// askLaunchIdentity asks the daemon for the launch ID of its exit waiter.
// An older daemon may close the connection on this unknown request, so the
// stop connects again; an invalid ID counts as no answer.
func askLaunchIdentity(ctx context.Context, metadata *client.DaemonMetadata) launchIdentityAnswer {
	daemon, err := client.DaemonClientConnect(ctx, *metadata)
	if err != nil {
		return launchIdentityAnswer{}
	}
	management := client.NewManagementClient(daemon)
	defer management.Close()
	reading, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	id, err := management.LaunchIdentity(reading)
	if err != nil || id != nil && !core.ValidLaunchID(*id) {
		return launchIdentityAnswer{}
	}
	return launchIdentityAnswer{answered: true, id: id}
}

func stopDaemonInner(ctx context.Context, startup startLockHeld, metadata *client.DaemonMetadata, fallback stopFallback) (bool, error) {
	answering := false
	attempt := func() error {
		daemon, err := client.DaemonClientConnect(ctx, *metadata)
		if err != nil {
			return err
		}
		management := client.NewManagementClient(daemon)
		defer management.Close()
		// Capture ownership before sending Stop to a legacy container.
		if metadata.Pid == 0 {
			if record, err := matchingContainerOwner(metadata); !(err == nil && record != nil) {
				reading, cancel := context.WithTimeout(ctx, 2*time.Second)
				identity, err := requestDaemonIdentity(reading, daemon)
				timedOut := ctx.Err() == nil && errors.Is(reading.Err(), context.DeadlineExceeded)
				cancel()
				if err != nil {
					if timedOut {
						return l10n.Errorf("time out reading the legacy container daemon's identity: deadline has elapsed")
					}
					return err
				}
				answering = true
				if err := ensureContainerOwnerRecorded(ctx, startup, metadata, &identity.Placement); err != nil {
					return stopAborted{err: err}
				}
			}
		}
		return management.Stop(ctx)
	}
	err := attempt()
	var aborted stopAborted
	if errors.As(err, &aborted) {
		return false, aborted.err
	}
	requestObservation := core.StopRequestAccepted
	switch {
	case err == nil:
	case fallback == stopFallbackGraceful:
		requestObservation = core.StopRequestFailedGraceful
	default:
		requestObservation = core.StopRequestFailedForce
	}
	decision := core.StopAfterRequest(requestObservation)
	switch {
	case decision == core.StopRequestDecisionDrain && err == nil:
		if err := waitForDaemonRelease(ctx, metadata, client.StopDrainTimeout); err != nil {
			return false, l10n.Errorf("the daemon accepted the stop but its release could not be verified: %w", err)
		}
		return true, nil
	case (decision == core.StopRequestDecisionForce || decision == core.StopRequestDecisionFail) && err != nil:
	default:
		panic("stop request observation")
	}
	release, probeErr := probeDaemonRelease(ctx, metadata)
	if probeErr != nil {
		return false, probeErr
	}
	switch release.kind {
	case daemonReleaseExited:
		if err := clearExitedDaemon(metadata); err != nil {
			return false, err
		}
		return false, nil
	case daemonReleaseReplaced:
		return true, nil
	case daemonReleaseStillOwned:
		if decision == core.StopRequestDecisionForce {
			if err := signalDaemon(ctx, metadata); err != nil {
				return false, err
			}
			return true, nil
		}
		return false, l10n.Errorf("The Mjolnir daemon still owns its store and did not acknowledge the stop. Run `mj daemon stop --force` to stop it: %w", err)
	case daemonReleaseUnknown:
		if fallback == stopFallbackForce && metadata.Pid == 0 && !answering {
			cleared, clearErr := clearUnreachableContainerRecord(ctx, metadata)
			if clearErr != nil {
				return false, clearErr
			}
			if cleared {
				return true, nil
			}
		}
		return false, fmt.Errorf("%s: %w", release.reason, err)
	}
	panic(fmt.Sprintf("unclassified daemon release %v", release.kind))
}

// stopAborted carries an error that ends stopDaemon at once, as Rust's `?`
// inside the stop attempt does, instead of falling back to the release
// probe.
type stopAborted struct{ err error }

func (e stopAborted) Error() string { return e.err.Error() }

// clearUnreachableContainerRecord clears a legacy container daemon's stale
// record. The caller holds the startup lock and has explicitly forced
// legacy recovery.
func clearUnreachableContainerRecord(ctx context.Context, metadata *client.DaemonMetadata) (bool, error) {
	otherOwner, ownerErr := client.ReadContainerOwner()
	if ownerErr != nil {
		otherOwner = nil
	}
	if otherOwner != nil && otherOwner.Matches(metadata) {
		return false, nil
	}
	connecting, cancel := context.WithTimeout(ctx, 2*time.Second)
	daemon, err := connectReadyContainer(connecting, metadata)
	cancel()
	if err == nil {
		daemon.Close()
		return false, nil
	}
	removed, err := removeMatchingMetadata(metadata)
	if err != nil {
		return false, err
	}
	if !removed {
		return false, l10n.Errorf("The daemon.json record changed while stopping the Mjolnir daemon. Run the stop command again.")
	}
	if err := client.RemoveAPIEndpointIfMatching(func(endpoint *client.APIEndpointMetadata) bool {
		return endpoint.Pid == 0 && !(otherOwner != nil &&
			otherOwner.APIAddress != nil && *otherOwner.APIAddress == endpoint.Address &&
			otherOwner.APIToken != nil && *otherOwner.APIToken == endpoint.Token)
	}); err != nil {
		return false, err
	}
	fmt.Fprintln(os.Stderr, l10n.F("Cleared the stale container daemon record in %s.", client.MetadataPath()))
	if ownerErr != nil {
		if err := clearUnreadableContainerOwner(); err != nil {
			return false, err
		}
	}
	return true, nil
}

// signalDaemon stops the daemon metadata names after it did not answer a
// protocol stop: SIGTERM on Unix, which every supported daemon handles as
// graceful cancellation. Windows has no SIGTERM, and the daemon has no
// console to receive Ctrl-Break, so it is terminated; its state is in the
// store and its workers keep running, so the next daemon recovers it as
// after a crash.
func signalDaemon(ctx context.Context, metadata *client.DaemonMetadata) error {
	if metadata.Pid == 0 {
		record, err := matchingContainerOwner(metadata)
		if err != nil {
			return err
		}
		if record == nil {
			return l10n.Errorf("the container daemon no longer has a matching daemon-container.json owner record")
		}
		// Forcing the container to stop also stops its workers.
		if err := stopContainer(ctx, record.Runtime, record.ContainerID); err != nil {
			return err
		}
		return clearExitedDaemon(metadata)
	}
	placement := daemonIdentityOrLegacy(ctx, metadata).Placement
	if name, inContainer := placement.Container(); inContainer && placement.Runtime != nil {
		if err := stopContainer(ctx, *placement.Runtime, name); err != nil {
			return err
		}
		return clearExitedDaemon(metadata)
	}
	if err := signalHostDaemon(metadata); err != nil {
		return err
	}
	return waitForDaemonRelease(ctx, metadata, client.StopTimeoutDuration())
}

// hostPID is what runs at a daemon's recorded PID, judged by its command
// line, and by when it started if that cannot be read, so a reused PID
// cannot stand in for the daemon.
type hostPID int

const (
	hostPIDDaemon hostPID = iota
	// hostPIDNotDaemon: gone, or running something other than
	// `mj daemon-run`.
	hostPIDNotDaemon
	// hostPIDUnreadable: the process exists and may be the daemon, but its
	// command line cannot be read. A daemon in the middle of exiting looks
	// like this on macOS and Windows: its arguments are gone before its PID
	// is.
	hostPIDUnreadable
)

// hostPIDOf is what runs at the PID metadata records.
func hostPIDOf(metadata *client.DaemonMetadata) hostPID {
	pid := metadata.Pid
	if !client.ProcessIsAlive(pid) {
		return hostPIDNotDaemon
	}
	// The command line is read only when the refresh asks for it.
	if command, ok := core.ProcessCommandLine(pid); ok && len(command) > 0 {
		if len(command) > 1 && command[1] == "daemon-run" {
			return hostPIDDaemon
		}
		return hostPIDNotDaemon
	}
	// The system also withholds the command line of processes that are not
	// this user's, and after a restart one of those can hold the PID for as
	// long as the host is up.
	if !client.ProcessIsAlive(pid) || startedAfterDaemon(metadata) {
		return hostPIDNotDaemon
	}
	return hostPIDUnreadable
}

// startedAfterDaemon is whether the process at the PID metadata records
// started after the daemon wrote that record, so that it cannot be the
// daemon. Both times are in whole seconds. False when either is unknown.
func startedAfterDaemon(metadata *client.DaemonMetadata) bool {
	recorded, err := time.Parse(time.RFC3339, metadata.StartedAt)
	if err != nil {
		return false
	}
	started, ok := client.ProcessStartTime(metadata.Pid)
	return ok && started > recorded.Unix()
}

// hostPIDIsDaemon is whether the daemon still runs at the PID metadata
// records, for a caller about to signal it. An unreadable command line is
// inconclusive, so it is an error here.
func hostPIDIsDaemon(metadata *client.DaemonMetadata) (bool, error) {
	switch hostPIDOf(metadata) {
	case hostPIDDaemon:
		return true, nil
	case hostPIDNotDaemon:
		return false, nil
	case hostPIDUnreadable:
		return false, l10n.Errorf("could not read the command line for Mjolnir daemon PID %d", metadata.Pid)
	}
	panic(fmt.Sprintf("unclassified host PID state for %d", metadata.Pid))
}

// DaemonPresence is what the keep-alive last saw when it refreshed this
// client's presence: DaemonPresenceAttached, DaemonPresenceMissing or
// DaemonPresenceUpgraded. Values compare with ==.
//
//sumtype:decl
type DaemonPresence interface{ isDaemonPresence() }

// DaemonPresenceAttached: a daemon answered and knows this client is
// attached.
type DaemonPresenceAttached struct{}

// DaemonPresenceMissing: no daemon answered. Reason goes to the log, never to
// the screen, so it stays English.
type DaemonPresenceMissing struct{ Reason string }

// DaemonPresenceUpgraded: a newer installed daemon owns the instance. The
// terminal must preserve its local state and re-exec that build before
// reading the store again.
type DaemonPresenceUpgraded struct{ Target UpgradeTarget }

func (DaemonPresenceAttached) isDaemonPresence() {}
func (DaemonPresenceMissing) isDaemonPresence()  {}
func (DaemonPresenceUpgraded) isDaemonPresence() {}

// Attachment is the keep-alive task and what it reports about the daemon.
type Attachment struct {
	Task     *core.JoinHandle[struct{}]
	Presence *async.WatchCell[DaemonPresence]
	// DaemonBuild is the `build_version` of the daemon that answered the
	// last refresh, so the dashboard can say which daemon it is using. It
	// is what that daemon published when the refresh connected to it, never
	// a value remembered from startup: a daemon replaced by another build
	// shows as the new one within one refresh. Empty while no daemon
	// answers (Rust's `None`; a published build is never empty).
	DaemonBuild *async.WatchCell[string]
}

const attachmentRefreshDisplayTimeout = 5 * time.Second

// attachmentRefreshPeriod is how often the keep-alive refreshes.
const attachmentRefreshPeriod = 2 * time.Second

// MaintainAttachment keeps this client's presence fresh in whatever daemon
// is running, until cancellation ends (Rust's CancellationToken).
//
// This is a two-second timer, not a user action, so it only ever
// reconnects. It deliberately does not start a daemon: a timer cannot
// express the intent to start one, and when the client's own executable has
// been replaced on disk the daemon it would start runs code the user has
// already discarded. That is exactly how a stopped daemon used to come back
// on an old build, beating the restart that had just stopped it. When no
// daemon answers, the surface says so and offers its explicit restart
// instead.
func MaintainAttachment(cancellation context.Context, clientID string) Attachment {
	presence := async.NewWatchCell[DaemonPresence](DaemonPresenceAttached{})
	daemonBuild := async.NewWatchCell[string]("")
	task := core.Spawn(func() struct{} {
		// tokio's interval: the first tick is at once; a late tick delays
		// the ones after it (MissedTickBehavior::Delay).
		next := time.Now()
		for {
			timer := time.NewTimer(time.Until(next))
			select {
			case <-cancellation.Done():
				timer.Stop()
				return struct{}{}
			case <-timer.C:
			}
			ticked := time.Now()
			refreshing, cancel := context.WithTimeout(cancellation, attachmentRefreshDisplayTimeout)
			observed, observedBuild, err := observeAttachment(refreshing, clientID)
			timedOut := errors.Is(refreshing.Err(), context.DeadlineExceeded)
			cancel()
			if cancellation.Err() != nil {
				return struct{}{}
			}
			if timedOut {
				err = errors.New("Err(Elapsed(()))") //l10n:ignore only logged: the reason of DaemonPresenceMissing goes to the log
			} else if err != nil {
				err = fmt.Errorf("Ok(Err(%s))", err) //l10n:ignore only logged: the reason of DaemonPresenceMissing goes to the log
			}
			if err != nil {
				reason := "could not refresh daemon attachment: " + err.Error()
				slog.Warn("could not refresh daemon attachment", "error", err)
				observed, observedBuild = DaemonPresenceMissing{Reason: reason}, ""
			}
			// Only a change is sent, so a daemon that keeps answering does
			// not wake the render loop every two seconds.
			if daemonBuild.Borrow() != observedBuild {
				daemonBuild.SendReplace(observedBuild)
			}
			if presence.Borrow() != observed {
				presence.SendReplace(observed)
			}
			next = ticked.Add(attachmentRefreshPeriod)
		}
	})
	return Attachment{Task: task, Presence: presence, DaemonBuild: daemonBuild}
}

// observeAttachment is one refresh: what it saw of the daemon, and the build
// the daemon it attached to published. A daemon that did not take the
// attachment is not the daemon in use, so it names no build.
func observeAttachment(ctx context.Context, clientID string) (DaemonPresence, string, error) {
	target, err := upgradedDaemonExecutable(ctx)
	if err != nil {
		return nil, "", err
	}
	if target != nil {
		return DaemonPresenceUpgraded{Target: *target}, "", nil
	}
	daemon, err := client.ConnectExisting(ctx)
	if err != nil {
		return nil, "", err
	}
	defer daemon.Close()
	build := daemon.BuildVersion()
	api, err := daemon.HTTP(ctx)
	if err != nil {
		return nil, "", err
	}
	attached, err := api.TryAttach(ctx, clientID)
	if err != nil {
		return nil, "", err
	}
	if attached {
		return DaemonPresenceAttached{}, build, nil
	}
	return DaemonPresenceMissing{Reason: "daemon upgrade handoff is in progress"}, "", nil
}

// UpgradeTarget is the newer build an upgraded daemon runs.
type UpgradeTarget struct {
	Executable string
	Generation string
}

// continueUnderUpgradedBuild finishes a one-shot command under the daemon's
// newer build, as a dashboard does when an upgrade replaces its daemon. args
// name only what is left to do, so nothing the command already did is
// repeated. It returns only when the newer build could not be started.
func continueUnderUpgradedBuild(target *UpgradeTarget, args []string) error {
	slog.Info("continuing this command under the daemon's newer build",
		"executable", target.Executable, "args", fmt.Sprintf("%q", args))
	fmt.Fprintln(os.Stderr, l10n.F("Mjolnir upgraded; continuing with %s.", target.Executable))
	environment := setCommandEnv(os.Environ(), "MJ_UPGRADE_DAEMON", target.Generation)
	environment = setCommandEnv(environment, "MJOLNIR_NO_UPDATE_CHECK", "1")
	if runtime.GOOS != "windows" {
		err := syscall.Exec(target.Executable, append([]string{target.Executable}, args...), environment)
		return l10n.Errorf("continue under the upgraded build %s: %w", target.Executable, err)
	}
	command := exec.Command(target.Executable, args...)
	command.Env = environment
	status, err := core.RunInteractive(command)
	if err != nil {
		return l10n.Errorf("continue under the upgraded build %s: %w", target.Executable, err)
	}
	code := status.ExitCode()
	if code < 0 {
		code = 1
	}
	os.Exit(code)
	return nil
}

// upgradedDaemonExecutable is the newer build to continue under, or nil.
func upgradedDaemonExecutable(ctx context.Context) (*UpgradeTarget, error) {
	connector, err := client.DaemonConnectorShared(ctx)
	if err != nil {
		return nil, err
	}
	if connector.IsSSH() {
		return nil, nil
	}
	metadata, err := client.ReadMetadataAny()
	if err != nil {
		return nil, nil
	}
	identity := daemonIdentityOrLegacy(ctx, &metadata)
	build, err := daemonBuildOf(&metadata, &identity.Placement)
	if err != nil {
		return nil, err
	}
	newer := build.release > 0
	if !newer && metadata.ProtocolVersion <= client.ProtocolVersion {
		return nil, nil
	}
	// A container daemon runs the image's own executable; there is no local
	// file this client could continue under. The next command starts the
	// client's own build in the ordinary way.
	if _, inContainer := identity.Placement.Container(); inContainer {
		return nil, nil
	}
	generation := identity.InstanceID
	if generation == "" {
		generation = strconv.FormatUint(uint64(metadata.Pid), 10) + ":" + metadata.StartedAt
	}
	// Do not loop if another installer replaced the executable again during
	// handoff.
	if current, ok := os.LookupEnv("MJ_UPGRADE_DAEMON"); ok && current == generation {
		return nil, nil
	}
	executable, ok := client.ProcessExecutablePath(metadata.Pid)
	if !ok {
		return nil, nil
	}
	if info, err := os.Stat(executable); err != nil || !info.Mode().IsRegular() {
		return nil, nil
	}
	return &UpgradeTarget{Executable: executable, Generation: generation}, nil
}

// printEndpoint prints this machine's daemon endpoint as JSON (`mj daemon
// endpoint`). Machine endpoint discovery is always local to this launcher.
// In particular, an SSH placement here must not recursively launch another
// SSH client.
func printEndpoint(ctx context.Context, existing bool) error {
	// The output, and the errors a launcher reads beside it, are for programs.
	speakEnglish()
	path := core.ConfigPath()
	placement, err := core.DaemonConfigLoadPlacement(path)
	if err != nil {
		return err
	}
	if placement.Runtime == core.DaemonRuntimeSsh {
		return fmt.Errorf("%s: daemon endpoint cannot follow SSH placement; choose host, docker or podman on this machine", path) //l10n:ignore the command speaks English: its output is for programs
	}
	var daemon *client.DaemonClient
	if existing {
		if daemon, err = client.ConnectExisting(ctx); err != nil {
			return fmt.Errorf("no running daemon available for daemon endpoint --existing: %w", err) //l10n:ignore the command speaks English: its output is for programs
		}
	} else if daemon, err = ConnectOrStart(ctx); err != nil {
		return err
	}
	defer daemon.Close()
	endpoint, err := daemon.Endpoint(ctx)
	if err != nil {
		return err
	}
	configPath := core.ConfigPath()
	endpoint.ConfigPath = &configPath
	body, err := core.SerdeJSON(endpoint)
	if err != nil {
		return err
	}
	fmt.Println(string(body))
	return nil
}
