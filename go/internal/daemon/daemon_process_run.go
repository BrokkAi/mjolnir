// Port of mj-daemon/src/daemon/process.rs: `run_daemon_process` and
// `run_daemon_runtime`.

package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"maps"
	"net"
	"net/netip"
	"os"
	"runtime"
	"slices"
	"strings"
	"time"
	"weak"

	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/controller"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/daemonfeed"
	"github.com/BrokkAi/mjolnir/go/internal/githubrelevance"
	"github.com/BrokkAi/mjolnir/go/internal/githubwatch"
	"github.com/BrokkAi/mjolnir/go/internal/history"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"github.com/BrokkAi/mjolnir/go/internal/profilecatalog"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
	"github.com/BrokkAi/mjolnir/go/internal/telemetry"
	"github.com/BrokkAi/mjolnir/go/internal/workerlaunch"
	"github.com/BrokkAi/mjolnir/go/internal/workerstaging"
)

// mailboxActorDigest contains only facts report reconciliation reads; transcript
// chunks and relay cursors deliberately do not enter it.
type mailboxActorDigest struct {
	connected, hasSnapshot, hasLast, live, retry, protocolKnown                                  bool
	last, liveOrdinal, finishOrdinal                                                             uint64
	alive                                                                                        uint32
	protocol                                                                                     uint32
	execution                                                                                    core.RelayExecutionState
	handbacks, finishes                                                                          int
	queueError, loginFingerprint, retryIntent, recoveryCommand, recoveryNotice                   string
	materializedExecution                                                                        uint8
	recoverySubmitted                                                                            bool
	activeTurn                                                                                   bool
	activeCommand, steeredInto, queuedCommands, assessmentStatus, assessmentAction, retryCommand string
	assessmentRevision                                                                           uint64
	retrySubmitted                                                                               bool
	requests                                                                                     core.SharedSnapshot[[]core.SubagentToolRequest]
	completions                                                                                  core.SharedSnapshot[[]core.SubagentCompletion]
}

func mailboxDigest(view client.ManagedSessionView) mailboxActorDigest {
	d := mailboxActorDigest{connected: view.Connected}
	snapshot := view.Snapshot
	if snapshot == nil {
		return d
	}
	d.hasSnapshot = true
	switch snapshot.Materialized.Execution.(type) {
	case core.MaterializedExecutionStateIdle:
		d.materializedExecution = 1
	case core.MaterializedExecutionStateRunning:
		d.materializedExecution = 2
	case core.MaterializedExecutionStateClosing:
		d.materializedExecution = 3
	case core.MaterializedExecutionStateClosed:
		d.materializedExecution = 4
	}
	d.activeTurn = snapshot.Materialized.ActiveTurn != nil
	if active := snapshot.Materialized.ActiveTurn; active != nil {
		d.activeCommand = active.CommandID
		if active.SteeredInto != nil {
			d.steeredInto = *active.SteeredInto
		}
	}
	if len(snapshot.Materialized.QueuedPrompts) > 0 {
		var ids strings.Builder
		for _, prompt := range snapshot.Materialized.QueuedPrompts {
			ids.WriteString(prompt.CommandID)
			ids.WriteByte(0)
		}
		d.queuedCommands = ids.String()
	}
	d.requests, d.completions = snapshot.SubagentRequests, snapshot.SubagentCompletions
	if snapshot.SubagentQueueError != nil {
		d.queueError = *snapshot.SubagentQueueError
	}
	if last := snapshot.Materialized.LastTurnOutcome; last != nil {
		d.hasLast, d.last = true, last.CompletedOrdinal
	}
	op := snapshot.Operational.Get()
	if assessment := op.Assessment; assessment != nil {
		d.assessmentRevision, d.assessmentStatus = assessment.Revision, string(assessment.Status)
		if assessment.Action != nil {
			d.assessmentAction = string(*assessment.Action)
		}
	}
	if retry := op.CapacityRetry; retry != nil {
		d.retryCommand, d.retrySubmitted = retry.CommandID, retry.Submitted
	}
	d.execution = op.Execution
	d.handbacks, d.finishes = len(op.RecordedHandbacks), len(op.LocallyReportedFinishes)
	for _, receipt := range op.LocallyReportedFinishes {
		d.finishOrdinal = max(d.finishOrdinal, receipt.CompletedOrdinal)
	}
	if protocol := store.PublishedWorkerRelayProtocol(snapshot); protocol != nil {
		d.protocolKnown, d.protocol = true, *protocol
	}
	if op.WorkLiveness != nil {
		d.live, d.liveOrdinal, d.alive = true, op.WorkLiveness.CompletedOrdinal, op.WorkLiveness.Alive
	}
	d.retry = op.CapacityRetry != nil || op.RetryAssessmentPending || op.AuthenticationRetryIntent != nil || op.AuthenticationRetryWaiting != nil || op.JevRateLimit != nil
	if recovery := op.Continuation.QuotaRecovery; recovery != nil {
		d.retry = true
		d.recoveryCommand, d.recoveryNotice, d.recoverySubmitted = recovery.CompletedCommandID, recovery.Notice, recovery.Submitted
	}
	if op.HeldLoginFingerprint != nil {
		d.loginFingerprint = *op.HeldLoginFingerprint
	}
	if op.AuthenticationRetryIntent != nil {
		d.retryIntent = *op.AuthenticationRetryIntent
	}
	return d
}

func (d mailboxActorDigest) deliveryChanged(other mailboxActorDigest) bool {
	return d.connected != other.connected || d.protocolKnown != other.protocolKnown || d.protocol != other.protocol
}

func (r *RuntimeState) wakeMailboxActorChange(id string, old, next mailboxActorDigest) {
	if old == next || r.ownerField == nil {
		return
	}
	withOwner(r, func(owner *runtimeStateOwner) struct{} {
		if _, ok := owner.indexes.reportParents.Get(id); ok &&
			(old.connected != next.connected || old.hasSnapshot != next.hasSnapshot || old.requests != next.requests || old.completions != next.completions || old.queueError != next.queueError) {
			r.mailboxWake.wakeParents(id)
		}
		// The child's delegation queue also affects its handback.
		if relation := owner.controller().State.Subagents.GetShared(id); relation != nil {
			r.mailboxWake.wakeChild(relation.ParentSessionID, id)
		}
		return struct{}{}
	})
}

// RunDaemonProcess runs the daemon until it is asked to stop. ctx is the
// process's runtime: it bounds the startup waits, and never the shutdown ones,
// which always finish (the writer commits what it accepted before it stops).
func RunDaemonProcess(ctx context.Context, launchID *string, logFile *string) error {
	// The daemon serves clients in different languages, so its own text is
	// English whatever its environment says; what it draws for a client takes
	// that client's l10n.Localizer.
	l10n.Configure(string(l10n.English))
	if worker, found := core.FindWorkerAncestor(uint32(os.Getpid())); found {
		slog.Warn("daemon ancestry warning", "detail", core.DaemonAncestryWarning(&worker), "worker_root", worker.Root)
	}
	// Checked before the store is locked so a bad value fails fast and leaves
	// no daemon state behind.
	owner, stopWatching, err := core.ContextUntilFixtureOwnerExits(nil)
	if err != nil {
		return err
	}
	defer stopWatching()
	cancellation := newCancellationToken(targets.CoordinatorInstall(nil, nil).Token())
	opening := time.Now()
	layout := core.CurrentDataLayout()
	fence, err := controller.AcquireDaemonStoreFence()
	if err != nil {
		return fmt.Errorf("acquire daemon store fence: %w", err)
	}
	defer fence.Drop()
	if err := checkLaunchAdmission(&layout, launchID); err != nil {
		return err
	}
	storeLock, err := controller.AcquireMigrationLockAt(layout.Root())
	if err != nil {
		var owned *controller.StoreAlreadyOwnedError
		if errors.As(err, &owned) {
			switch core.DaemonAtFence(core.DaemonFenceStoreBusy) {
			case core.DaemonDecisionExitStoreOwned:
				return err
			default:
				panic("store-busy decision")
			}
		}
		return err
	}
	// Release the store only when this run returns, never while a panic
	// unwinds: Go writes the crash file after deferred calls run, and a
	// successor that owned the store before then would find the file
	// header-only and delete it. The operating system releases the lock when
	// the process exits, after the crash file is written. The worker keeps
	// its root the same way.
	defer func() {
		if recovered := recover(); recovered != nil {
			panic(recovered)
		}
		storeLock.Drop()
	}()
	// Reopen by path: unlinking admission while the store was being acquired
	// must supersede this launch before it can serve.
	if err := checkLaunchAdmission(&layout, launchID); err != nil {
		storeLock.Drop()
		fence.Drop()
		return err
	}
	switch core.DaemonAtFence(core.DaemonFenceAdmitted) {
	case core.DaemonDecisionStart:
	default:
		panic("admitted launch decision")
	}
	if err := controller.RecoverDestinationExportOnStartup(); err != nil {
		return err
	}
	// Resolve ownership identity only after admission and export recovery so
	// an aborted startup never seeds instance-identity before an export retry.
	instanceName, _ := core.InstanceName()
	instanceIdentity, err := core.EnsureInstanceIdentityAt(instanceName, layout.Root())
	if err != nil {
		return err
	}
	// A destroy that finds no database must publish its record before this open.
	databaseWriter, err := store.StartDatabaseWriter(instanceIdentity)
	fence.Drop()
	if err != nil {
		return err
	}
	// An interrupted config ID rename may rewrite config.toml. Complete it
	// under startup admission before taking the single configuration snapshot.
	startupWork, recoveryErr := core.UpgradeStartupRecovery()
	if recoveryErr == nil {
		defer startupWork.Release()
		_, recoveryErr = controller.ControllerRecoverConfigIDRename()
	}
	// Telemetry never stops the daemon from starting: a step that fails
	// lowers the decision (no upload, then no collection) and says so.
	cfg, configErr := core.ConfigLoad()
	instance, named := core.InstanceName()
	if !named {
		instance = ""
	}
	decision := telemetry.Decide(cfg.Telemetry, configErr, os.Getenv, core.IsDevelopmentBuild(), instance, telemetry.CompiledDSN)
	consentUnknown := false
	// A configuration that could not be read is not an opt-out: collect
	// nothing this run, but leave the consent and the unsent events alone.
	if configErr != nil {
		slog.Warn("could not read the configuration; not collecting telemetry this run", "error", configErr)
	} else if consented, err := telemetry.UpdateConsent(layout.Root(), decision); err != nil {
		consentUnknown = true
		slog.Warn("could not record telemetry upload consent; collecting without upload", "error", err)
		decision.Upload, decision.Consent = false, ""
		decision.Destination = telemetry.DestinationFor(decision.Capture())
		decision.Reason = "consent not recorded"
		decision.ReasonCode = telemetry.ReasonConsentNotRecorded
	} else {
		decision = consented
	}
	var spool *telemetry.Spool
	deliberatelyOff := configErr == nil && !decision.Collect
	if decision.Collect {
		opened, err := telemetry.OpenSpool(layout.Root(), decision.Consent)
		if err != nil {
			slog.Warn("could not open the telemetry spool; not collecting", "error", err)
			decision = telemetry.Decision{
				Unavailable: true,
				Reason:      "spool not opened",
				ReasonCode:  telemetry.ReasonSpoolNotOpened,
			}
			decision.Destination = telemetry.DestinationFor(decision.Capture())
		} else {
			spool = opened
		}
	}
	// Clients bind their crash files to this daemon's stable identity.
	if storeInstanceID, err := store.DaemonInstanceID(); err != nil {
		slog.Warn("could not read the daemon instance ID; not taking client crashes this run", "error", err)
	} else {
		decision.InstanceID = telemetry.ClientCrashInstanceID(storeInstanceID)
	}
	telemetry.SetStartDecision(decision)
	slog.Info("telemetry decided", "collect", decision.Collect, "upload", decision.Upload, "reason", decision.Reason)
	if spool != nil {
		// With the current generation unknown, every pending generation
		// might be the one the user consented to, so none is discarded.
		if !consentUnknown {
			if err := spool.DiscardPending(); err != nil {
				slog.Warn("could not discard pending telemetry", "error", err)
			}
		}
		oldest, err := client.OldestRetainedDaemonLog(layout.LogsDir())
		if err != nil {
			slog.Warn("could not inspect retained daemon logs", "error", err)
		} else if !oldest.IsZero() {
			if err := spool.Prune(oldest); err != nil {
				slog.Warn("could not prune telemetry spool", "error", err)
			}
		}
		stopSpool := telemetry.StartSpool(ctx, spool, decision.Destination)
		defer stopSpool()
	} else if deliberatelyOff {
		// Only collection turned off discards unsent events; a spool that
		// failed to open, or a configuration that could not be read, keeps
		// them for a later start.
		if err := telemetry.DiscardPendingExisting(layout.Root(), ""); err != nil {
			slog.Warn("could not discard pending telemetry", "error", err)
		}
		if oldest, err := client.OldestRetainedDaemonLog(layout.LogsDir()); err != nil {
			slog.Warn("could not inspect retained daemon logs", "error", err)
		} else if !oldest.IsZero() {
			if err := telemetry.PruneExisting(layout.Root(), oldest); err != nil {
				slog.Warn("could not prune telemetry spool", "error", err)
			}
		}
	}
	setupDaemonCrashCapture(ctx, layout.LogsDir(), logFile)
	sidecar := core.CurrentDataLayout().DaemonLaunchSidecar()
	var previousLaunch *core.DaemonLaunch
	switch bytes, readErr := os.ReadFile(sidecar); {
	case readErr == nil:
		var launch core.DaemonLaunch
		if err := json.Unmarshal(bytes, &launch); err != nil {
			slog.Warn("could not read previous daemon launch identity", "error", err)
		} else {
			previousLaunch = &launch
		}
	case errors.Is(readErr, fs.ErrNotExist):
	default:
		slog.Warn("could not read previous daemon launch identity", "error", readErr)
	}
	// Preserve the predecessor's identity until its crash has been reported.
	reportUncleanPreviousDaemon(previousLaunch, logFile)
	maintainDaemonLaunchSidecar(sidecar, launchID, logFile)
	logStartupPhase("open the store", opening)
	var epilogue epilogueClock
	outcome := async.Result[struct{}]{Err: runDaemonRuntime(ctx, &epilogue, owner.Done(), cancellation, launchID, cfg, configErr, recoveryErr, startupWork)}
	cancelToken(cancellation)
	if epilogue.began.IsZero() {
		// Initialization failed before the runtime-owned epilogue existed.
		// The same process-level bound still applies to closing the writer.
		epilogue.start(nil)
	}
	epilogue.stopWriter(databaseWriter, &outcome)
	epilogue.begin("retire daemon launch identity")
	if outcome.Err == nil && launchID != nil {
		sidecar := core.CurrentDataLayout().DaemonLaunchSidecar()
		maintainDaemonLaunchSidecar(sidecar, nil, nil)
	}
	epilogue.finish()
	return outcome.Err
}

func (epilogue *epilogueClock) stopWriter(databaseWriter *store.DatabaseWriterOwner, outcome *async.Result[struct{}]) {
	// The writer commits every write it accepted before it stops, so this is
	// the one wait after the epilogue that durability requires. Timed, so a
	// slow exit says whether the writer or the runtime held it.
	writerStep := epilogue.begin("shut down database writer")
	writerResult, joinErr := core.SpawnBlocking(func() error { return databaseWriter.Shutdown() }).Join(context.Background())
	writerShutdown := async.Result[struct{}]{Err: writerResult}
	if joinErr != nil {
		writerShutdown.Err = fmt.Errorf("database writer shutdown task panicked: %w", joinErr)
	}
	writerStep.record(outcome, writerShutdown)
}

func imageRefreshFailureNotice(report daemonfeed.ImageRefreshReportFailed) string {
	return imageRefreshFailureWords(report).English()
}

// imageRefreshFailureWords is imageRefreshFailureNotice in pieces, for each
// client's language to word.
func imageRefreshFailureWords(report daemonfeed.ImageRefreshReportFailed) l10n.Message {
	if report.Platform != "" {
		return l10n.Msg("Could not pull image %s for %s on %s: %s", report.Image, report.Platform, report.Host, report.Error)
	}
	return l10n.Msg("Could not pull image %s on %s: %s", report.Image, report.Host, report.Error)
}

// listenerAddress is `listener.local_addr()`.
func listenerAddress(listener net.Listener) (netip.AddrPort, error) {
	tcp, ok := listener.Addr().(*net.TCPAddr)
	if !ok {
		return netip.AddrPort{}, fmt.Errorf("%s is not a TCP address", listener.Addr())
	}
	return netip.AddrPortFrom(tcp.AddrPort().Addr().Unmap(), uint16(tcp.Port)), nil
}

// joinTask is `handle.await.map_err(anyhow::Error::new)`.
func joinTask(handle *core.JoinHandle[struct{}]) async.Result[struct{}] {
	_, err := handle.Join(context.Background())
	return async.Result[struct{}]{Err: err}
}

// errorResult is a cleanup step's `Result<()>`.
func errorResult(err error) async.Result[struct{}] {
	return async.Result[struct{}]{Err: err}
}

// serviceResult is `match outcome { Some(result) => result, None =>
// task.await.context(what).and_then(identity) }`: the result the serving loop
// already collected, or the task's own.
func serviceResult(recorded *async.Result[struct{}], collected bool, task *core.JoinHandle[async.Result[struct{}]], what string) async.Result[struct{}] {
	if collected {
		return *recorded
	}
	result, err := task.Join(context.Background())
	if err != nil {
		return async.Result[struct{}]{Err: fmt.Errorf("%s: %w", what, err)}
	}
	return result
}

// resultTask runs work as a task whose result is a `Result<()>`.
func resultTask(work func() error) *core.JoinHandle[async.Result[struct{}]] {
	return core.Spawn(func() async.Result[struct{}] {
		return async.Result[struct{}]{Err: work()}
	})
}

// startupOwnership is what the bootstrap's recovery of interrupted work
// settled: the Move sessions, the sessions a lifecycle owns again, and the
// sessions whose Move was closing them.
type startupOwnership struct {
	destroys       []string
	moveSessions   map[string]struct{}
	lifecycleOwned map[string]struct{}
	moveCloses     map[string]struct{}
}

func runDaemonRuntime(ctx context.Context, epilogue *epilogueClock, ownerExited <-chan struct{}, cancellation context.Context, launchID *string, config core.Config, configErr, recoveryErr error, startupWork *core.UpgradeWork) error {
	if configErr != nil {
		return configErr
	}
	if recoveryErr != nil {
		return recoveryErr
	}
	uploads := core.CurrentDataLayout().UploadsDir()
	if _, err := os.Stat(uploads); err == nil {
		if err := os.RemoveAll(uploads); err != nil {
			return err
		}
	} else if !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	progress, err := daemonProgressMonitorStart()
	if err != nil {
		return err
	}
	defer progress.Drop()
	defer startPprofListener(ctx)()
	startupBegan := time.Now()
	// Before this daemon can start a checkpoint, so every checkpoint file older
	// than this belongs to a checkpoint that no longer runs.
	started := time.Now()
	defer startupWork.Release()
	// Before this daemon can retire a clone, so all of these are an earlier one's.
	inheritedTreeRemovals, err := store.ListPendingTreeRemovals()
	if err != nil {
		return fmt.Errorf("list pending tree removals: %w", err)
	}
	// Before this daemon can serve a card: drop the image copies no open card
	// holds, and keep the pending ones for the copies to start once serving.
	if err := store.SweepDecisionArtifacts(); err != nil {
		return fmt.Errorf("recover decision card images: %w", err)
	}
	// Freeze worker sources before any session can be created or upgraded.
	// Copying binaries belongs on a blocking task, never the runtime event loop.
	if _, err := blockingTask(ctx, "worker source snapshot task failed", func() (struct{}, error) {
		return struct{}{}, workerstaging.PinWorkerBinarySources()
	}); err != nil {
		return err
	}
	// Lock files outlive the SSH masters they guarded (launch finding R3-11).
	if _, err := blockingTask(ctx, "SSH master lock cleanup task failed", func() (struct{}, error) {
		core.SshSessionsRemoveStaleMasterLocks()
		return struct{}{}, nil
	}); err != nil {
		return err
	}
	// Records written before secret references were stored as references hold
	// the resolved values. Rewrite them before anything reads or serves them.
	if _, err := store.ScrubResolvedTargetSecrets(&config); err != nil {
		return fmt.Errorf("remove resolved secrets from recorded target settings: %w", err)
	}
	if _, err := store.RecoverInterruptedCheckpointingSessions(time.Now().UTC().Format("2006-01-02T15:04:05Z")); err != nil {
		return err
	}
	if err := controller.ReconcileExportCleanup(); err != nil {
		slog.Warn("could not finish interrupted workspace export cleanup; will retry on next startup", "error", err)
	}
	if _, err := controller.ReconcileManagedCheckpointArchives(); err != nil {
		return err
	}

	loading := time.Now()
	type loadedSessions struct {
		controller controller.Controller
		skipReplay map[string]struct{}
	}
	loadedState, err := blockingTask(ctx, "prepare persisted daemon sessions", func() (loadedSessions, error) {
		skipReplay, err := prepareFailedDestroys()
		if err != nil {
			return loadedSessions{}, err
		}
		state, err := store.LoadState()
		if err != nil {
			return loadedSessions{}, err
		}
		loaded := controller.Controller{Config: config, State: state}
		if err := loaded.PreparePersistedSessions(); err != nil {
			return loadedSessions{}, err
		}
		retired, err := store.LoadRetiredHarnessSessions()
		if err != nil {
			return loadedSessions{}, err
		}
		var outstanding []string
		for index := range retired {
			session := &retired[index]
			if session.OwnedEnvironment != nil && session.OwnedEnvironment.Phase != store.EnvironmentPhaseReclaimed {
				outstanding = append(outstanding, fmt.Sprintf("%s (%s)", session.SessionID, session.HarnessKind))
			}
		}
		if len(outstanding) > 0 {
			slog.Warn("retired-harness sessions still own environments",
				"details_command", core.MjCommand("doctor"), "remove_command", core.MjCommand("destroy --session <id>"),
				"count", len(outstanding), "sessions", strings.Join(outstanding, ", "))
		}
		for index := range retired {
			skipReplay[retired[index].SessionID] = struct{}{}
		}
		return loadedSessions{controller: loaded, skipReplay: skipReplay}, nil
	})
	if err != nil {
		return err
	}
	loaded, skipReplay := loadedState.controller, loadedState.skipReplay
	startupConfig := core.DeepClone(loaded.Config)
	if _, err := core.SpawnBlockingIn(ctx, func() struct{} {
		syncRoleAssignments(&startupConfig)
		return struct{}{}
	}).Join(ctx); err != nil {
		slog.Warn("role assignment sync task failed", "error", err)
	}
	logStartupPhase("load persisted sessions", loading)
	// A local session an earlier release started from a profile home keeps
	// running from it until it is next staged. The link has to be in place
	// before any launch configuration is refreshed or any credential sync runs.
	{
		linkState := loaded.State
		if _, err := blockingTask(ctx, "earlier sessions' profile home link task failed", func() (struct{}, error) {
			workerlaunch.LinkProfileHomesOfEarlierSessions(&linkState)
			return struct{}{}, nil
		}); err != nil {
			return err
		}
	}
	// A container launcher chooses the endpoint and token, because it
	// publishes the port and writes `daemon.json` itself; otherwise the daemon
	// picks both.
	listen := netip.AddrPortFrom(netip.AddrFrom4([4]byte{127, 0, 0, 1}), 0)
	if address, set := core.EnvOverride("DAEMON_LISTEN"); set {
		parsed, err := netip.ParseAddrPort(address)
		if err != nil {
			return fmt.Errorf("MJ_DAEMON_LISTEN is not an address: %s: %w", core.RustDebugString(address), err)
		}
		listen = parsed
	}
	listener, err := net.Listen("tcp", listen.String())
	if err != nil {
		return fmt.Errorf("bind the Mjolnir daemon endpoint %s: %w", listen, err)
	}
	defer listener.Close()
	var token string
	if override, set := core.EnvOverride("DAEMON_TOKEN"); set && override != "" {
		token = override
	} else if token, err = randomHex(32); err != nil {
		return err
	}
	listenerAddr, err := listenerAddress(listener)
	if err != nil {
		return err
	}
	instanceID, err := randomHex(16)
	if err != nil {
		return err
	}
	metadata := client.DaemonMetadata{
		ProtocolVersion: client.ProtocolVersion,
		Pid:             uint32(os.Getpid()),
		Address:         listenerAddr,
		Token:           token,
		StartedAt:       time.Now().UTC().Format("2006-01-02T15:04:05Z"),
		// The version, with the revision and build times as semver build
		// metadata that older clients ignore; see `mj_client::build_identity`.
		BuildVersion: client.ThisBuild().Published(),
		// This is the daemon's own answer to "which start are you": a fresh
		// random value every time the process starts, so a client can tell a
		// replacement from the daemon it was talking to without a PID.
		InstanceID: instanceID,
		// Keeping this answer in the daemon means clients no longer read
		// `/proc`.
		Placement: placement(),
	}
	// The HTTP API endpoint is prepared beside the daemon's own, before the
	// session manager starts, so a bad address or a port in use fails while
	// nothing that needs an epilogue runs. The API server closes the listener
	// when it stops; until it takes it over, this deferred close owns it.
	placementArg := metadata.Placement
	apiOverride, apiOverrideSet := core.EnvOverride("DAEMON_API_LISTEN")
	var apiOverridePtr *string
	if apiOverrideSet {
		apiOverridePtr = &apiOverride
	}
	apiListen, err := parseAPIListenAddress(apiOverridePtr, &placementArg)
	if err != nil {
		return err
	}
	apiListener, err := net.Listen("tcp", apiListen)
	if err != nil {
		return fmt.Errorf("bind the Mjolnir HTTP API endpoint %s: %w", apiListen, err)
	}
	defer apiListener.Close()
	apiAddress, err := listenerAddress(apiListener)
	if err != nil {
		return err
	}
	var apiTokenOverride *string
	if override, set := core.EnvOverride("DAEMON_API_TOKEN"); set {
		apiTokenOverride = &override
	}
	apiTokenValue, err := apiToken(apiTokenOverride)
	if err != nil {
		return err
	}
	apiEndpoint := client.APIEndpointMetadata{
		Address:         apiAddress,
		Token:           apiTokenValue,
		Pid:             metadata.Pid,
		InstanceID:      metadata.InstanceID,
		ProtocolVersion: metadata.ProtocolVersion,
	}
	materializedSeed, err := blockingTask(ctx, "daemon materialized session seed task panicked", loadMaterializedSeed)
	if err != nil {
		return err
	}
	activity, err := blockingTask(ctx, "load Activity", store.LoadActivityState)
	if err != nil {
		return err
	}
	// Start the primary manager after store preparation. Bootstrap failures
	// below have an awaited epilogue just like failures in the serving loop.
	delegationTx, delegationUpdates := sessionruntime.DelegationChannel()
	// The catalog is built with the manager's control handle. Publish it
	// before serving the first worker history request.
	var historyBackend *ApiBackend
	historyReady := make(chan struct{})
	executeHistory := func(ctx context.Context, request core.HistoryRequest, caller *string, peerProtocol uint32) core.HistoryResult {
		select {
		case <-ctx.Done():
			return core.HistoryResultFailed(request.RequestID, ctx.Err())
		case <-historyReady:
		}
		pricing, _, err := historyBackend.usagePricingSnapshot()
		if err != nil {
			return core.HistoryResultFailed(request.RequestID, err)
		}
		return history.ExecuteWithPricing(ctx, request, caller, pricing, peerProtocol)
	}
	manager, err := sessionruntime.SpawnSessionManagerObserved(ctx, &delegationTx, executeHistory)
	if err != nil {
		return err
	}
	// The target refresher publishes policies before it publishes the first
	// targets, so each actor has a policy before it can be started.
	managerTargets := manager.Targets
	managerUpdates := manager.Updates
	managerControl := manager.Control
	managerShutdown := manager.Shutdown
	missingTargetFollowups := async.NewJoinSet[struct{}]()
	sessionGate := managerControl.SessionGate
	// Worker upgrades share admission with foreground lifecycle operations.
	workerUpgrades := WorkerUpgradeCoordinatorSpawn(managerControl, sessionGate)
	state, startupActive := newRuntimeState(
		managerControl,
		controller.Controller{Config: core.DeepClone(loaded.Config), State: loaded.State},
		sessionGate,
		workerUpgrades.Observer(),
	)
	state.shutdown = cancellation
	defer state.installRemovedHostNotice()()
	// Set as startup starts them; startupFailed awaits the ones that started.
	var (
		guardianClassifier    *githubrelevance.GuardianClassifier
		appleContainerStartup *core.JoinHandle[struct{}]
		delegationServices    services
		delegationTask        *core.JoinHandle[async.Result[struct{}]]
	)
	// startupFailed is the epilogue of every exit from here until the daemon
	// serves; the serving epilogue below owns every exit after that. It
	// awaits what startup started before the outer runner shuts the store
	// writer down.
	startupFailed := func(cause error) error {
		epilogue.start(nil)
		cancelToken(cancellation)
		// Before the lifecycles are interrupted: see stopStartupQueues.
		state.stopStartupQueues()
		workerUpgrades.Drop()
		if guardianClassifier != nil {
			guardianClassifier.Drop()
		}
		outcome := async.Result[struct{}]{Err: cause}
		if appleContainerStartup != nil {
			epilogue.begin("join Apple container startup after bootstrap failure").record(&outcome, joinTask(appleContainerStartup))
		}
		background := context.Background()
		epilogue.begin("shut down bootstrap worker upgrade coordinator").record(&outcome, errorResult(workerUpgrades.Shutdown(background)))
		if delegationTask != nil {
			epilogue.begin("join bootstrap delegation coordinator").record(&outcome, serviceResult(nil, false, delegationTask, "delegation coordinator task panicked"))
		}
		if guardianClassifier != nil {
			epilogue.begin("shut down bootstrap Wolf Guardian classifier").record(&outcome, errorResult(guardianClassifier.Shutdown(background)))
		}
		epilogue.begin("shut down code review host after bootstrap failure").record(&outcome, errorResult(state.ReviewHost().Shutdown(background)))
		epilogue.begin("cancel bootstrap lifecycle operations").record(&outcome, errorResult(state.cancelAndWaitLifecycles(background)))
		epilogue.begin("drain bootstrap startup deliveries").record(&outcome, errorResult(state.cancelAndJoinStartupPrompts(background)))
		epilogue.begin("join bootstrap startup create recovery").record(&outcome, errorResult(state.joinStartupCreateRecovery(background)))
		epilogue.begin("shut down bootstrap session manager").record(&outcome, errorResult(managerShutdown.Shutdown(background)))
		shutdownJoinSet(missingTargetFollowups)
		return outcome.Err
	}
	if err := state.initActivity(metadata.InstanceID, activity); err != nil {
		return startupFailed(err)
	}
	go state.Wiki().RunWarm(cancellation)
	state.launchID = launchID
	withOwner(state, func(owner *runtimeStateOwner) struct{} {
		owner.seedMaterialized(materializedSeed)
		return struct{}{}
	})
	syncRuntime := weak.Make(state)
	managerControl.DeadWorkerPark.Set(func(ctx context.Context, id string, target core.TargetLocator, executor core.CommandExecutor) func(context.Context) bool {
		runtime := syncRuntime.Value()
		if runtime == nil {
			return nil
		}
		return runtime.offerDeadWorkerPark(ctx, id, target, executor)
	})
	managerControl.InstallSyncRepositoryProvider(func(id string, repositories *[]core.SyncRepository) (sessionruntime.SyncInputs, error) {
		runtime := syncRuntime.Value()
		if runtime == nil {
			return sessionruntime.SyncInputs{}, errors.New("daemon stopped before repository resolution")
		}
		synced := withOwner(runtime, func(owner *runtimeStateOwner) controller.Controller {
			source := owner.controller()
			return controller.Controller{Config: core.DeepClone(source.Config), State: source.State}
		})
		return synced.LiveSyncInputs(id, core.ProcessExecutor{}, repositories)
	})
	managerControl.InstallKeepS3SyncProvider(func(ctx context.Context, id string, client *sessionruntime.RelayClient) error {
		runtime := syncRuntime.Value()
		if runtime == nil {
			return errors.New("daemon stopped before EC2 keep S3 sync")
		}
		synced := withOwner(runtime, func(owner *runtimeStateOwner) controller.Controller {
			source := owner.controller()
			return controller.Controller{Config: core.DeepClone(source.Config), State: source.State}
		})
		return synced.SyncSessionKeepToS3(ctx, id, client)
	})
	failureRuntime := weak.Make(state)
	managerControl.InstallHarnessFailureHandler(func(ctx context.Context, id string, failure sessionruntime.HarnessStartupFailure) (bool, error) {
		runtime := failureRuntime.Value()
		if runtime == nil {
			return false, errors.New("daemon stopped before readiness failure could be applied")
		}
		return runtime.failUnreadySession(ctx, id, failure)
	})
	managerControl.InstallMissingTargetHandler(func(ctx context.Context, id string, obs sessionruntime.MissingTargetObservation) (bool, func(), error) {
		runtime := failureRuntime.Value()
		if runtime == nil {
			return false, nil, errors.New("daemon stopped before missing target could be recorded")
		}
		return runtime.recordMissingTarget(ctx, id, obs, func(followup func(context.Context)) {
			if cancellation.Err() != nil {
				return
			}
			missingTargetFollowups.Spawn(cancellation, func(taskCtx context.Context) struct{} {
				followup(taskCtx)
				return struct{}{}
			})
		})
	})
	guardianClassifier = githubrelevance.NewGuardianClassifier(
		core.CurrentDataLayout().Root(),
		loaded.Config.Guardian.UseGPU,
		loaded.Config.Guardian.GpuDevice,
	)
	defer guardianClassifier.Drop()
	managerControl.InstallGuardianStatsRecorder(func(record core.GuardianReviewRecord) {
		core.SpawnBlocking(func() struct{} {
			if err := store.RecordGuardianReview(&record); err != nil {
				slog.Warn("could not record Guardian review", "error", err)
			}
			return struct{}{}
		})
	})
	managerControl.InstallGuardianStage1(&wolfGuardianStage1{value: guardianClassifier})
	uninstallInternalInferenceRecorder := installInternalInferenceRecorder(state)
	defer uninstallInternalInferenceRecorder()
	if !state.reviewerRuntime.Set(state) {
		panic("reviewer runtime installed once")
	}
	state.mailboxWake.wakeUnchecked()
	// Fires once the startup start of Apple's container service has finished,
	// however it ended, so the image refresher's first look sees the service
	// as startup left it instead of mid-start.
	appleContainerSettled := newCancellationToken(context.Background())
	appleTargetConfigured := false
	for _, target := range config.Targets {
		if _, apple := target.(core.TargetTemplateAppleContainer); apple {
			appleTargetConfigured = true
			break
		}
	}
	appleContainerStartup = spawnAppleContainerStartup(state, cancellation, appleContainerSettled, appleTargetConfigured)
	// Bootstrap already owns live managers. Capture its error so those owners
	// are shut down before the process-level writer can be closed.
	bootstrapping := time.Now()
	ownership, bootstrapErr := func() (startupOwnership, error) {
		if err := state.hydrateDeadConfiguredEc2Operations(ctx); err != nil {
			return startupOwnership{}, err
		}
		type moveRecovery struct {
			operations []core.MoveOperation
			closes     map[string]struct{}
		}
		recovery, err := blocking(ctx, func() (moveRecovery, error) {
			operations, closes, err := store.LoadMoveRecovery()
			return moveRecovery{operations, closes}, err
		})
		if err != nil {
			return startupOwnership{}, err
		}
		moveOperations := slices.DeleteFunc(recovery.operations, func(operation core.MoveOperation) bool {
			_, skip := skipReplay[operation.Selection.SessionID]
			return skip
		})
		resumeOwners, moveOperations, err := state.recoverResumes(ctx, moveOperations, skipReplay)
		if err != nil {
			return startupOwnership{}, err
		}
		moves := len(moveOperations)
		moveSessions := map[string]struct{}{}
		for index := range moveOperations {
			moveSessions[moveOperations[index].Selection.SessionID] = struct{}{}
		}
		// Prune stale grants before admitting recovered Moves; reconciliation
		// runs under the daemon lifetime, including idle shutdown.
		controller.SpawnEC2GrantReconcileBackground(cancellation, map[string]struct{}{})
		moveOwners, err := state.recoverMoves(ctx, moveOperations, recovery.closes, skipReplay)
		if err != nil {
			return startupOwnership{}, err
		}
		lifecycleOwned := moveOwners.moves
		maps.Copy(lifecycleOwned, resumeOwners)
		restartIntents, err := blocking(ctx, store.LoadSessionRestarts)
		if err != nil {
			return startupOwnership{}, err
		}
		restartIntents = slices.DeleteFunc(restartIntents, func(intent store.SessionRestartIntent) bool {
			_, owned := resumeOwners[intent.SessionID]
			return owned
		})
		restartIntents, destroys := state.partitionRestarts(startupActive, restartIntents, skipReplay)
		maps.Copy(lifecycleOwned, skipReplay)
		for index := range restartIntents {
			lifecycleOwned[restartIntents[index].SessionID] = struct{}{}
		}
		restarts := len(restartIntents)
		restarted, err := state.recoverRestarts(ctx, restartIntents)
		if err != nil {
			return startupOwnership{}, err
		}
		maps.Copy(lifecycleOwned, restarted)
		createIntents, err := blocking(ctx, store.LoadSessionCreateIntents)
		if err != nil {
			return startupOwnership{}, err
		}
		createIntents = slices.DeleteFunc(createIntents, func(intent store.SessionCreateIntent) bool {
			_, skip := skipReplay[intent.SessionID]
			_, owned := resumeOwners[intent.SessionID]
			return skip || owned
		})
		creates := len(createIntents)
		created, err := state.recoverCreates(ctx, cancellation, createIntents)
		if err != nil {
			return startupOwnership{}, err
		}
		maps.Copy(lifecycleOwned, created)
		type cleanupCounts struct{ retained, startup int }
		counts := withOwner(state, func(owner *runtimeStateOwner) cleanupCounts {
			return cleanupCounts{retained: owner.indexes.retainedCleanup.Len(), startup: owner.indexes.startupCleanup.Len()}
		})
		state.resumeRetainedCleanups(ctx)
		state.resumeStartupCleanups(ctx, cancellation, true)
		slog.Info("daemon startup: recovery of moves, restarts and cleanups queued",
			"moves", moves, "restarts", restarts, "creates", creates,
			"retained_cleanups", counts.retained, "startup_cleanups", counts.startup)
		if err := state.restoreStartupDeliveries(ctx); err != nil {
			return startupOwnership{}, err
		}
		if err := restorePendingSessionNotices(ctx, state); err != nil {
			return startupOwnership{}, err
		}
		for session := range loaded.State.Sessions.Values() {
			if session.PendingContainerResize() != nil {
				state.resumeContainerResize(session.ID)
			}
		}
		return startupOwnership{destroys: destroys, moveSessions: moveSessions, lifecycleOwned: lifecycleOwned, moveCloses: moveOwners.closes}, nil
	}()
	logStartupPhase("recover moves and startup deliveries", bootstrapping)
	if bootstrapErr != nil {
		return startupFailed(bootstrapErr)
	}
	// The delegation coordinator and the HTTP API start inside the fallible
	// startup: a failure here still runs startupFailed.
	delegationServices, delegationTask = delegationSpawn(state, managerControl, *delegationUpdates, cancellation)
	historyBackend = delegationServices.Backend
	close(historyReady)
	apiOptions, apiTask, err := startAPI(ctx, apiListener, apiEndpoint.Token, cancellation, managerControl, state, delegationServices, state.revisions)
	if err != nil {
		return startupFailed(err)
	}
	// From here on every exit flows through the serving epilogue, which
	// joins everything started below.
	moveSessions, moveOwned, moveCloses := ownership.moveSessions, ownership.lifecycleOwned, ownership.moveCloses
	// Checkpoint files that a cancelled or interrupted checkpoint left in a
	// local worker root. Deleting them can take minutes after a long leak, so
	// this runs beside the daemon rather than before it serving. It stops at
	// shutdown, and the next start finishes it.
	checkpointSweep := core.SpawnBlocking(func() struct{} {
		controller.SweepLocalCheckpointLeftovers(core.NewBoundedProcessExecutor(15*time.Second), started, func() bool { return cancellation.Err() != nil })
		return struct{}{}
	})
	stagingSweep := core.SpawnBlocking(func() struct{} {
		state.removeLeftoverStaging(cancellation, newStagingSweep())
		return struct{}{}
	})
	mirrorSweepCancellation := newCancellationToken(cancellation)
	mirrorSweep := core.SpawnBlocking(func() struct{} {
		finished, err := func() (bool, error) {
			snapshot, err := store.ReadSessionMirrorSweepSnapshot()
			if err != nil {
				return false, err
			}
			sessions := map[string]struct{}{}
			for _, id := range snapshot.Sessions {
				sessions[id] = struct{}{}
			}
			builds := map[mirrorBuild]struct{}{}
			for _, build := range snapshot.Builds {
				builds[mirrorBuild{build.SessionID, build.BuildDir}] = struct{}{}
			}
			layout := core.CurrentDataLayout()
			path := layout.SessionMirrorBuildDir("", "")
			swept, err := sweepSessionMirrors(path, started, sessions, builds, mirrorSweepCancellation)
			if err != nil || !swept {
				return false, err
			}
			return sweepMirrorArchives(layout.MirrorArchiveTempDir(), started, mirrorSweepCancellation)
		}()
		switch {
		case err != nil:
			slog.Warn("session mirror sweep failed", "error", alternateText(err))
		case !finished:
			slog.Debug("session mirror sweep cancelled; it will resume next start")
		}
		return struct{}{}
	})
	// Host snapshot cache 48-hour expiry sweep and timer. Holds no daemon
	// handoff admission; stops on cancellation and rebuilds from SQLite rows
	// at the next daemon startup.
	hostSnapshotCacheExpiry := core.Spawn(func() struct{} {
		wakeup := controller.HostSnapshotCacheWakeup()
		const backoff = 900 * time.Second
		for {
			if cancellation.Err() != nil {
				return struct{}{}
			}
			if _, err := core.SpawnBlocking(func() struct{} {
				controller.SweepExpiredHostSnapshotCache(core.NewBoundedProcessExecutor(15*time.Second), time.Now().UTC(), func() bool { return cancellation.Err() != nil })
				return struct{}{}
			}).Join(context.Background()); err != nil {
				slog.Warn("the host snapshot cache sweep failed", "error", err.Error())
			}
			if cancellation.Err() != nil {
				return struct{}{}
			}
			var sleepFor *time.Duration
			earliest, joinErr := core.SpawnBlocking(func() async.Result[*string] {
				written, err := store.EarliestHostSnapshotCacheWrittenAt()
				return async.Result[*string]{Value: written, Err: err}
			}).Join(context.Background())
			switch {
			case joinErr != nil:
				slog.Warn("host_snapshot_cache expiry query task failed; retrying after backoff", "error", joinErr)
				delay := backoff
				sleepFor = &delay
			case earliest.Err != nil:
				slog.Warn("host_snapshot_cache expiry query failed; retrying after backoff", "error", alternateText(earliest.Err))
				delay := backoff
				sleepFor = &delay
			case earliest.Value == nil:
			default:
				written, err := time.Parse(time.RFC3339, *earliest.Value)
				if err != nil {
					slog.Warn("invalid host_snapshot_cache written_at timestamp; retrying expiry sweep after backoff", "ts", *earliest.Value, "error", err)
					delay := backoff
					sleepFor = &delay
				} else if remaining := time.Until(written.Add(controller.HostSnapshotCacheTtl)); remaining <= 0 {
					// Overdue row remained (e.g. unreachable host); retry after backoff.
					delay := backoff
					sleepFor = &delay
				} else {
					sleepFor = &remaining
				}
			}
			waitCtx, stopWaiting := context.WithCancel(context.Background())
			woken := make(chan struct{})
			go func() {
				defer close(woken)
				_ = wakeup.Notified(waitCtx)
			}()
			var timeout <-chan time.Time
			var timer *time.Timer
			if sleepFor != nil {
				timer = time.NewTimer(*sleepFor)
				timeout = timer.C
			}
			select {
			case <-cancellation.Done():
				stopWaiting()
				<-woken
				if timer != nil {
					timer.Stop()
				}
				return struct{}{}
			case <-woken:
			case <-timeout:
			}
			stopWaiting()
			<-woken
			if timer != nil {
				timer.Stop()
			}
		}
	})
	storeCleanup := core.Spawn(func() struct{} {
		storeCleanupRun(ctx, cancellation)
		return struct{}{}
	})
	var apiOutcome async.Result[struct{}]
	apiCollected := false
	// Reviewer prewarm holds no admission: it is cancelled with the daemon
	// and planned again from the session records by the next one.
	reviewerPrewarm := prewarmSpawn(state, cancellation)
	// Recovery can inspect the initial turn immediately. Install the quota
	// owner and its current profile identities before starting that reader.
	feed := continuationSpawn(state, *managerUpdates, cancellation)

	// CPU publication is bounded and reconstructed from workers. It holds no
	// admission during handoff and exits with the daemon's cancellation token.
	cpuPublication := core.Spawn(func() struct{} {
		receiver := manager.SessionCPU
		nextPublication := time.Now()
		for {
			select {
			case <-cancellation.Done():
				return struct{}{}
			case <-receiver.ChangedReady():
				if err := receiver.Changed(cancellation); err != nil {
					if cancellation.Err() == nil {
						slog.Error("session CPU publication channel closed")
					}
					return struct{}{}
				}
			}
			// Publish the first update promptly, then coalesce other actors'
			// updates. A separate polling phase adds a needless ten seconds.
			wait := time.NewTimer(time.Until(nextPublication))
			select {
			case <-cancellation.Done():
				wait.Stop()
				return struct{}{}
			case <-wait.C:
			}
			receiver.BorrowAndUpdate()
			state.publishRevision()
			nextPublication = time.Now().Add(10 * time.Second)
		}
	})
	projectCatalog := core.Spawn(func() struct{} {
		state.projects().Run(newCancellationToken(cancellation))
		return struct{}{}
	})
	// Before the web viewer starts: it shows this service's readings.
	capacityService := spawnCapacityService(state, cancellation)
	idleParkedSuspend := spawnIdleParkedOrchestratorSuspender(state, cancellation)
	idleParkSweep := spawnIdleParkSweeper(state, cancellation)
	availabilityTask := resultTask(func() error { return run(ctx, state, cancellation) })
	var availabilityOutcome async.Result[struct{}]
	availabilityCollected := false
	notificationPruning := resultTask(func() error { return pruneReadNotifications(ctx, state, cancellation) })
	jevNotices := core.Spawn(func() struct{} {
		publishNotices(ctx, state, cancellation)
		return struct{}{}
	})

	// The first publication uses the same owner-filtered inputs as every
	// refresh, after bootstrap re-admits interrupted lifecycle work.
	targetRefresh := spawnManagerTargetRefresher(managerTargets, cancellation, state)
	compatibilityWatch := spawnStoreCompatibilityWatch(cancellation)
	// Holds no admission: handoff cancels it (see the spawn's own comment).
	var quotaHarnessPrewarm *core.JoinHandle[struct{}]
	if runtime.GOOS != "windows" {
		// Rust: #[cfg(unix)]
		quotaHarnessPrewarm = SpawnQuotaHarnessPrewarm(WithConfigOf(state, EnabledQuotaProfiles), cancellation)
	}
	imageRefresh := SpawnImageRefresher(
		func() core.Config {
			return WithConfigOf(state, func(config *core.Config) core.Config { return core.DeepClone(*config) })
		},
		func(report daemonfeed.ImageRefreshReport) {
			// A background download is the daemon's own work, not a session's,
			// so these notices carry an empty session id and reach every
			// workspace.
			var words l10n.Message
			switch report := report.(type) {
			case daemonfeed.ImageRefreshReportStarted:
				words = l10n.Msg("Downloading image %s for %s…", report.Image, report.Host)
			case daemonfeed.ImageRefreshReportPulled:
				words = l10n.Msg("Image %s is ready on %s.", report.Image, report.Host)
			case daemonfeed.ImageRefreshReportFailed:
				words = imageRefreshFailureWords(report)
			case daemonfeed.ImageRefreshReportHostFailed:
				switch report.Step {
				case refreshStepPrepare:
					words = l10n.Msg("Could not prepare the image refresh on %s: %s", report.Host, report.Error)
				case refreshStepEngineStatus:
					words = l10n.Msg("Could not check the container engine on %s: %s", report.Host, report.Error)
				case refreshStepReconcile:
					words = l10n.Msg("Could not reconcile Nitro sandbox images on %s: %s", report.Host, report.Error)
				}
			}
			state.pushNoticeMsg("", words)
		},
		appleContainerSettled,
		cancellation,
	)
	_, exitWhenIdle := core.EnvOverrideOS("DAEMON_EXIT_WHEN_IDLE")
	idleTick, stopIdleTick := startInterval(100 * time.Millisecond)
	defer stopIdleTick()
	recoveryTick, stopRecoveryTick := startInterval(250 * time.Millisecond)
	defer stopRecoveryTick()
	backgroundPolicyTick, stopBackgroundPolicyTick := startInterval(time.Second)
	defer stopBackgroundPolicyTick()
	// How often the harness readiness wait is looked at. The wait itself is
	// minutes long, so this only bounds how late a failure is noticed, and it
	// reads in-memory state rather than the store.
	progressTick, stopProgressTick := startInterval(time.Second)
	defer stopProgressTick()
	interruptedClose := async.NewUnbounded[LifecycleUpdate]()
	var interruptedCloseTasks []*core.JoinHandle[struct{}]
	interruptedCloseIDs := map[string]struct{}{}
	for _, id := range interruptedSuspendSessionIDs(startupActive) {
		interruptedCloseIDs[id] = struct{}{}
	}
	maps.Copy(interruptedCloseIDs, moveCloses)
	for _, sessionID := range slices.Sorted(maps.Keys(interruptedCloseIDs)) {
		if _, owned := moveOwned[sessionID]; owned {
			continue
		}
		recoveryState := state
		recoveryShutdown := cancellation
		updates := interruptedClose
		// A child's durable close is resumed by every daemon. Its worker
		// connection may be unavailable for minutes and must not hold startup
		// admission after the daemon begins serving.
		// An accepted origin-delta suspend waits on its worker, which owns the
		// durable stop request; the next daemon resumes that wait. Any other
		// recovery holds startup admission only until its suspend's lifecycle
		// registers and owns admission itself (recoverSuspension).
		var upgradeWork *core.UpgradeWork
		hosts, hostErr := windowsCleanupHosts(ctx, sessionID)
		deferred := hostErr != nil || len(hosts) != 0
		if !deferred && !loaded.State.Subagents.ContainsKey(sessionID) && !loaded.SuspendWaitIsWorkerOwned(sessionID) {
			upgradeWork = startupWork.Clone()
		}
		id := sessionID
		interruptedCloseTasks = append(interruptedCloseTasks, core.Spawn(func() struct{} {
			report, recovered := recoveryState.recoverInterruptedSuspend(ctx, recoveryShutdown, id, deferred, upgradeWork)
			if !report {
				return struct{}{}
			}
			update := LifecycleUpdate{SessionID: id, DeferredCleanup: false}
			if recovered != nil {
				update.Result = async.Result[daemonfeed.LifecycleSuccess]{Err: recovered}
			} else {
				update.Result = async.Result[daemonfeed.LifecycleSuccess]{Value: daemonfeed.LifecycleSuccessClosed{}}
			}
			if err := updates.Send(update); err != nil {
				slog.Debug("suspension recovery receiver stopped")
			}
			return struct{}{}
		}))
	}
	interruptedCloses := len(interruptedCloseTasks)
	// A destroy that failed left its record in `Error` with the target still
	// present; it is finished the way `mj destroy` finishes it. The branch is
	// kept, because whether to delete it was that command's choice and is not
	// recorded.
	for _, sessionID := range ownership.destroys {
		recoveryState := state
		recoveryShutdown := cancellation
		updates := interruptedClose
		hosts, hostErr := windowsCleanupHosts(ctx, sessionID)
		deferred := hostErr != nil || len(hosts) != 0
		var upgradeWork *core.UpgradeWork
		if !deferred {
			upgradeWork = startupWork.Clone()
		}
		id := sessionID
		interruptedCloseTasks = append(interruptedCloseTasks, core.Spawn(func() struct{} {
			report, recovered := recoveryState.recoverInterruptedDestroy(ctx, recoveryShutdown, id, deferred, upgradeWork)
			if !report {
				return struct{}{}
			}
			update := LifecycleUpdate{SessionID: id, DeferredCleanup: false}
			if recovered != nil {
				update.Result = async.Result[daemonfeed.LifecycleSuccess]{Err: recovered}
			} else {
				update.Result = async.Result[daemonfeed.LifecycleSuccess]{Value: daemonfeed.LifecycleSuccessForceDestroyed{}}
			}
			_ = updates.Send(update)
			return struct{}{}
		}))
	}
	interruptedDestroys := len(interruptedCloseTasks) - interruptedCloses
	slog.Info("daemon startup: interrupted closes and destroys resumed",
		"interrupted_closes", interruptedCloses, "interrupted_destroys", interruptedDestroys)
	// Whatever is still in an in-flight lifecycle state now has no owner: the
	// moves, the interrupted closes, and the checkpointing rows above are
	// every operation that legitimately resumes. The list comes from the
	// startup snapshot, so a session created after this cannot be caught by
	// it, and the writes run off this path because they touch the database.
	var reconciliation *core.JoinHandle[struct{}]
	{
		owned := maps.Clone(moveOwned)
		maps.Copy(owned, moveSessions)
		unowned := unownedInterruptedLifecycles(startupActive, owned)
		slog.Info("daemon startup: interrupted lifecycles to mark failed", "sessions", len(unowned))
		if len(unowned) > 0 {
			reconciliationConfig := core.DeepClone(loaded.Config)
			upgradeWork := startupWork.Clone()
			reconciliation = core.Spawn(func() struct{} {
				defer upgradeWork.Release()
				reconciled, joinErr := core.SpawnBlocking(func() async.Result[int] {
					persisted, err := store.LoadState()
					if err != nil {
						return async.Result[int]{Err: err}
					}
					loadedAgain := controller.Controller{Config: reconciliationConfig, State: persisted}
					count := 0
					for _, entry := range unowned {
						sessionID, cause := entry.V0, entry.V1
						switch failed, err := loadedAgain.FailInterruptedLifecycle(sessionID, cause); {
						case err != nil:
							slog.Warn("could not reconcile an interrupted lifecycle state", "session_id", sessionID, "error", alternateText(err))
						case failed:
							slog.Warn("session left in flight by a daemon restart marked failed", "session_id", sessionID, "cause", cause)
							count++
						}
					}
					return async.Result[int]{Value: count}
				}).Join(context.Background())
				switch {
				case joinErr != nil:
					slog.Warn("interrupted lifecycle reconciliation task failed", "error", joinErr)
				case reconciled.Err != nil:
					slog.Warn("could not load the controller to reconcile interrupted lifecycles", "error", alternateText(reconciled.Err))
				case reconciled.Value != 0:
					refreshRuntimeController(ctx, state)
				}
				return struct{}{}
			})
		}
	}
	// Rows left as tombstones by an older build, or by a discard that could
	// not finish before the daemon stopped. The list comes from the startup
	// snapshot, so a session that becomes lost after this is handled by the
	// view watcher instead.
	var tombstoneSweep *core.JoinHandle[struct{}]
	{
		tombstones := tombstoneSessionIDs(&loaded)
		slog.Info("daemon startup: tombstones to discard", "sessions", len(tombstones))
		if len(tombstones) > 0 {
			upgradeWork := startupWork.Clone()
			tombstoneSweep = core.Spawn(func() struct{} {
				defer upgradeWork.Release()
				for _, sessionID := range tombstones {
					state.discardLostSession(ctx, sessionID)
				}
				return struct{}{}
			})
		}
	}
	var phoneTask *core.JoinHandle[struct{}]
	if config.Phone.Enabled {
		phoneTask = spawnPhoneServer(config.Phone, cancellation, state, apiOptions)
	} else {
		state.setPhoneStatus(client.WebViewerStatusDisabled{})
		state.WebViewer.Publish(client.WebViewerAccessUnavailable{Message: "Web access is disabled. Enable [phone].enabled in your configuration, then restart the daemon."})
	}
	daemonMetadataPath := client.MetadataPath()
	clientTasks := async.NewJoinSet[struct{}]()
	var delegationOutcome async.Result[struct{}]
	delegationCollected := false
	mailboxTask := resultTask(func() error { return mailboxDeliveryRun(ctx, state, managerControl, cancellation) })
	githubWatchTask := resultTask(func() error { return githubwatch.Run(cancellation, state) })
	alertTask := resultTask(func() error { return runAlerts(ctx, state, cancellation) })
	// Never join at shutdown. A partly removed tree remains recorded for startup.
	treeRemovals := resultTask(func() error { return state.runTreeRemovals(cancellation, inheritedTreeRemovals, removeRetiredTree) })
	// Dormant worker cleanup is restartable. Like tree removal, it never
	// holds up shutdown for filesystem work.
	dormantWorkers, dormantDone := startDormantWorkerSweeps(cancellation)
	activityTask := resultTask(func() error { return runActivityFeedTracker(ctx, state, cancellation) })
	var activityOutcome async.Result[struct{}]
	activityCollected := false
	workCompleteTask := resultTask(func() error { return runWorkCompleteTracker(ctx, state, cancellation) })
	var workCompleteOutcome async.Result[struct{}]
	workCompleteCollected := false
	var alertOutcome, mailboxOutcome, githubWatchOutcome async.Result[struct{}]
	alertCollected, mailboxCollected, githubWatchCollected := false, false, false

	managerControl.SetOnSessionUnreachable(state.NotifySessionUnreachable)

	// Everything a client can use is initialized before this atomic
	// publication. From here on every exit, including an error from the test
	// hook or the event loop, flows through the same bounded epilogue.
	historyBackfill := core.Spawn(func() struct{} {
		drained, stop := watchDraining(ctx, true)
		defer stop()
		if waitForStartupRecoveryUnlessStopped(ctx, cancellation, drained) {
			state.retainCheckpointHistory(cancellation)
			var failures uint32
			for !stoppedForHandoffOrShutdown(cancellation, drained) {
				done, err := store.BackfillHistoryBatch(cancellation)
				if err == nil {
					if done {
						break
					}
					failures = 0
					continue
				}
				if stoppedForHandoffOrShutdown(cancellation, drained) {
					break
				}
				if failures == 0 {
					slog.Warn("history backfill failed, will retry", "error", err)
				}
				failures++
				select {
				case <-drained:
					return struct{}{}
				case <-cancellation.Done():
					return struct{}{}
				case <-time.After(core.BackoffDelay(time.Second, time.Minute, failures)):
				}
			}
		}
		return struct{}{}
	})
	toolDetailBackfill := core.Spawn(func() struct{} {
		backfillToolDetails(ctx, cancellation)
		return struct{}{}
	})
	turnSelectionBackfill := core.Spawn(func() struct{} {
		reconcileTurnSelections(ctx, cancellation)
		return struct{}{}
	})
	autoAFK := spawn(state, cancellation)
	ec2Replacement := spawnEc2ReplacementService(state, cancellation)
	state.setEc2ReplacementService(ec2Replacement)
	var autoAFKOutcome async.Result[struct{}]
	autoAFKCollected := false
	outcome := async.Result[struct{}]{Err: func() error {
		if err := client.WriteAPIEndpoint(&apiEndpoint); err != nil {
			return err
		}
		if err := writeMetadata(daemonMetadataPath, metadata); err != nil {
			return err
		}
		if err := reachTestHook(ctx, "daemon_metadata_before_listening"); err != nil {
			return err
		}
		slog.Info("daemon startup recovery finished",
			"elapsed_ms", time.Since(startupBegan).Milliseconds(),
			"resumed_close_and_destroy_tasks", len(interruptedCloseTasks))
		slog.Info("the daemon is serving")
		startupWork.Release()
		ec2Replacement.startStartupRecovery()
		goLogged("decision artifact copier", state.runDecisionArtifacts)

		// The accept goroutine hands each connection straight to its own
		// client task, so a slow session publication in the serving loop
		// never delays daemon identity requests or attachment refreshes.
		// The loop still waits for the next update of the session manager
		// on a goroutine that delivers its result, as the future a
		// `select!` leaves pending would.
		loopCtx, stopLoop := context.WithCancel(ctx)
		defer stopLoop()
		acceptFailed := make(chan error, 1)
		acceptStopped := make(chan struct{})
		acceptExited := make(chan struct{})
		go func() {
			defer close(acceptExited)
			if err := acceptClients(listener, metadata.Placement, acceptStopped, func(connection net.Conn) {
				// The serving loop joins this task, and the epilogue aborts
				// and joins whatever is left after this goroutine exits.
				clientTasks.Spawn(ctx, func(taskCtx context.Context) struct{} {
					if err := serveClient(taskCtx, connection, metadata, state, cancellation); err != nil {
						slog.Debug("daemon client disconnected", "error", alternateText(err))
					}
					return struct{}{}
				})
			}); err != nil {
				acceptFailed <- err
			}
		}()
		type feedUpdate struct {
			update sessionruntime.SessionManagerUpdate
			found  bool
			err    error
		}
		feedUpdates := make(chan feedUpdate, 1)
		feedPending := false
		mailboxDigests := make(map[string]mailboxActorDigest)
		defer func() {
			// Stop both waits before the epilogue touches what they use. The
			// listener stays open until the function returns: a connection
			// that arrives meanwhile is closed unserved.
			stopLoop()
			close(acceptStopped)
			if tcp, ok := listener.(*net.TCPListener); ok {
				_ = tcp.SetDeadline(time.Now())
			}
			<-acceptExited
			if feedPending {
				<-feedUpdates
			}
		}()
		supervise := func(name string, task *core.JoinHandle[async.Result[struct{}]], recorded *async.Result[struct{}], collected *bool) error {
			*collected = true
			return superviseService(ctx, task, recorded, cancellation, name)
		}
		for {
			progress.servingTick()
			if !feedPending {
				feedPending = true
				go func() {
					update, found, err := feed.next(loopCtx)
					feedUpdates <- feedUpdate{update: update, found: found, err: err}
				}()
			}
			var idle <-chan struct{}
			if exitWhenIdle && state.everAttached.Load() {
				idle = idleTick
			}
			select {
			case <-cancellation.Done():
				return nil
			case <-progressTick:
			case <-apiTask.Done():
				return supervise("loopback HTTP API", apiTask, &apiOutcome, &apiCollected)
			case <-autoAFK.Done():
				return supervise("auto AFK service", autoAFK, &autoAFKOutcome, &autoAFKCollected)
			case <-treeRemovals.Done():
				var result async.Result[struct{}]
				err := superviseService(ctx, treeRemovals, &result, cancellation, "tree removal service")
				return errors.Join(err, result.Err)
			case <-dormantDone:
				var result async.Result[struct{}]
				err := superviseService(ctx, dormantWorkers, &result, cancellation, "dormant worker cleanup")
				return errors.Join(err, result.Err)
			case <-activityTask.Done():
				return supervise("Activity service", activityTask, &activityOutcome, &activityCollected)
			case <-workCompleteTask.Done():
				return supervise("work-complete service", workCompleteTask, &workCompleteOutcome, &workCompleteCollected)
			case <-alertTask.Done():
				return supervise("notification service", alertTask, &alertOutcome, &alertCollected)
			case <-availabilityTask.Done():
				return supervise("availability service", availabilityTask, &availabilityOutcome, &availabilityCollected)
			case <-mailboxTask.Done():
				return supervise("mailbox outbox service", mailboxTask, &mailboxOutcome, &mailboxCollected)
			case <-githubWatchTask.Done():
				return supervise("GitHub watch service", githubWatchTask, &githubWatchOutcome, &githubWatchCollected)
			case <-delegationTask.Done():
				return supervise("delegation coordinator", delegationTask, &delegationOutcome, &delegationCollected)
			case <-idle:
				progress.phase(servingPhaseIdleCheck)
				state.pruneDeadClients()
				attachments := state.attachments()
				empty := len(*attachments) == 0
				state.attachmentsField.Unlock()
				if empty {
					return nil
				}
			case <-ownerExited:
				return nil
			case <-recoveryTick:
				progress.phase(servingPhaseRecovery)
				publishBackgroundResults(state, func(yield func(WorkerUpgradeResult) bool) {
					for {
						result, ok := workerUpgrades.TryResult()
						if !ok || !yield(result) {
							return
						}
					}
				})
			case <-backgroundPolicyTick:
				progress.phase(servingPhaseBackgroundPolicy)
				state.refreshBackgroundPolicies(ctx, clientTasks)
				state.resumeStartupCleanups(ctx, cancellation, false)
			case <-interruptedClose.Ready():
				progress.phase(servingPhaseSuspensionRecovery)
				completed, received, _ := interruptedClose.TryRecv()
				if !received {
					break
				}
				recovered := completed.Result.Err == nil
				if completed.Result.Err != nil {
					slog.Warn("daemon could not resume interrupted close", "session_id", completed.SessionID, "error", alternateText(completed.Result.Err))
				}
				refreshRuntimeController(ctx, state)
				if recovered && completed.DeferredCleanup {
					cleanup, err := state.startDeferredCleanup(ctx, completed.SessionID)
					if err != nil {
						slog.Warn("could not continue cleanup after interrupted close", "session_id", completed.SessionID, "error", alternateText(err))
						state.pushNoticef(completed.SessionID, "Could not continue container storage cleanup: %s", errorChainWords(err))
					} else {
						cleanup.Close()
					}
				}
			case err := <-acceptFailed:
				return err
			// The accept goroutine adds client tasks while this select waits.
			case <-clientTasks.Ready():
				if completed, joined := clientTasks.TryJoinNext(); joined && completed.Err != nil {
					slog.Warn("daemon client task failed", "error", completed.Err)
				}
			case <-missingTargetFollowups.Ready():
				if completed, joined := missingTargetFollowups.TryJoinNext(); joined && completed.Err != nil {
					slog.Error("missing target follow-up failed", "error", completed.Err)
				}
			case delivered := <-feedUpdates:
				feedPending = false
				progress.phase(servingPhaseSessionUpdate)
				// The feed says why it ended. A shutdown also stops the
				// continuation service and closes this channel, so a
				// closed channel is not evidence of a failure.
				if delivered.err != nil {
					return delivered.err
				}
				if !delivered.found {
					return nil
				}
				update := delivered.update
				digest := mailboxDigest(update.View)
				previousDigest, seenDigest := mailboxDigests[update.SessionID]
				changedDigest := !seenDigest || digest != previousDigest
				if raw := update.RawObservation; raw != nil && raw.Get().NativeSessionIsReady() &&
					update.View.Snapshot != nil && update.View.Snapshot.WorkerBuild != nil {
					build := *update.View.Snapshot.WorkerBuild
					type observation struct {
						profile string
						check   profilecatalog.ObservationCheck
					}
					found, observed := withOwner2(state, func(owner *runtimeStateOwner) (observation, bool) {
						session := owner.controller().State.Sessions.GetShared(update.SessionID)
						if session == nil || session.Target == nil {
							return observation{}, false
						}
						check, ok := profilecatalog.ObservationCheckFor(session.Target)
						if !ok {
							return observation{}, false
						}
						return observation{profile: session.LastProfile, check: check}, true
					})
					if observed {
						profile, check, snapshot := found.profile, found.check, *raw
						clientTasks.Spawn(ctx, func(taskCtx context.Context) struct{} {
							activity, err := core.UpgradeActivity("profile choice cache")
							if err != nil {
								return struct{}{}
							}
							defer activity.Release()
							switch changed, err := profilecatalog.Observe(taskCtx, profile, build, snapshot, check); {
							case err != nil:
								slog.Warn("could not cache observed profile choices", "error", err)
							case changed:
								if backend := state.quotaReportBackend(); backend != nil {
									backend.profileCatalogField.RereadFailed(profile)
									state.mailboxWake.wakeUnchecked()
								}
							}
							return struct{}{}
						})
					}
				}
				// Every session's view passes here whether or not anything is
				// attached, which is exactly what an automatic review needs to
				// see: the turn that just finished.
				// The continuation completion gate has already notified review.
				if err := state.publishSession(ctx, update.SessionID, update.View); err != nil {
					return err
				}
				if changedDigest {
					if digest.connected && !previousDigest.connected {
						state.NotifySessionReconnected(update.SessionID)
					}
					if !digest.connected && !digest.hasSnapshot {
						delete(mailboxDigests, update.SessionID)
					} else {
						mailboxDigests[update.SessionID] = digest
					}
					state.wakeMailboxActorChange(update.SessionID, previousDigest, digest)
				}
				if previousDigest.deliveryChanged(digest) {
					// State is published before waking the delivery owner, so
					// its readiness check observes the same session update.
					store.NotifyMailboxDeliveryTargetChanged(update.SessionID)
				}
			}
		}
	}()}

	progress.phase(servingPhaseShutdown)
	epilogue.start(&apiEndpoint)
	// Idle exit and fallible loop exits do not arrive through the termination
	// coordinator. Stop every daemon-owned task before closing the sole writer.
	// Signal the independent supervisors before the first join. Closing the
	// recovery gate also stops automatic relay polls. Keep the manager alive
	// for admitted commands and final syncs until their owners have joined.
	// Startup queues stop before the lifecycles whose wakes they wait on are
	// interrupted (see stopStartupQueues).
	cancelToken(cancellation)
	state.stopStartupQueues()
	workerUpgrades.Drop()
	guardianClassifier.Drop()
	background := context.Background()
	epilogue.begin("join history backfill")
	if _, err := historyBackfill.Join(background); err != nil {
		slog.Error("history backfill task failed", "error", err)
	}
	epilogue.begin("join tool detail backfill")
	if _, err := toolDetailBackfill.Join(background); err != nil {
		slog.Warn("tool detail backfill task failed", "error", err)
	}
	epilogue.begin("join turn selection reconciliation")
	if _, err := turnSelectionBackfill.Join(background); err != nil {
		slog.Warn("turn selection reconciliation task failed", "error", err)
	}
	epilogue.begin("join auto AFK timer").record(&outcome, serviceResult(&autoAFKOutcome, autoAFKCollected, autoAFK, "auto AFK task panicked"))
	epilogue.begin("join store cleanup").record(&outcome, joinTask(storeCleanup))
	epilogue.begin("join mailbox outbox service").record(&outcome, serviceResult(&mailboxOutcome, mailboxCollected, mailboxTask, "mailbox outbox service failed"))
	epilogue.begin("shut down Wolf Guardian classifier").record(&outcome, errorResult(guardianClassifier.Shutdown(background)))
	epilogue.begin("join GitHub watch service").record(&outcome, serviceResult(&githubWatchOutcome, githubWatchCollected, githubWatchTask, "GitHub watch service failed"))
	epilogue.begin("join Activity service").record(&outcome, serviceResult(&activityOutcome, activityCollected, activityTask, "Activity service failed"))
	epilogue.begin("join work-complete service").record(&outcome, serviceResult(&workCompleteOutcome, workCompleteCollected, workCompleteTask, "work-complete service failed"))
	epilogue.begin("join notification service").record(&outcome, serviceResult(&alertOutcome, alertCollected, alertTask, "notification service failed"))
	// Worker upgrade preparation does not hold up a handoff and may still be
	// running. Stop it first; the next daemon starts it again.
	// Closing the shared gate also cancels other background holders.
	epilogue.begin("shut down worker upgrade coordinator").record(&outcome, errorResult(workerUpgrades.Shutdown(background)))
	epilogue.begin("join continuation service").record(&outcome, errorResult(feed.join(background)))
	epilogue.begin("join delegation coordinator").record(&outcome, func() async.Result[struct{}] {
		if delegationCollected {
			return delegationOutcome
		}
		result, err := delegationTask.Join(background)
		if err != nil {
			return errorResult(err)
		}
		return result
	}())
	epilogue.begin("close interrupted lifecycle recovery")
	interruptedClose.Close()
	epilogue.begin("remove daemon metadata").record(&outcome, errorResult(removeDaemonMetadata(daemonMetadataPath)))
	epilogue.begin("remove HTTP API metadata").record(&outcome, errorResult(removeOwnedAPIEndpoint(&apiEndpoint)))
	epilogue.begin("shut down code review host").record(&outcome, errorResult(state.ReviewHost().Shutdown(background)))
	epilogue.begin("join CPU publication").record(&outcome, joinTask(cpuPublication))
	epilogue.begin("join project discovery").record(&outcome, joinTask(projectCatalog))
	epilogue.begin("join controller target refresher").record(&outcome, joinTask(targetRefresh))
	epilogue.begin("join store compatibility watch").record(&outcome, joinTask(compatibilityWatch))
	epilogue.begin("join reviewer prewarm").record(&outcome, joinTask(reviewerPrewarm))
	if quotaHarnessPrewarm != nil {
		epilogue.begin("join quota harness prewarm").record(&outcome, joinTask(quotaHarnessPrewarm))
	}
	epilogue.begin("join container image refresher").record(&outcome, joinTask(imageRefresh))
	if appleContainerStartup != nil {
		epilogue.begin("join Apple container startup").record(&outcome, joinTask(appleContainerStartup))
	}
	epilogue.begin("join idle parked suspender").record(&outcome, joinTask(idleParkedSuspend))
	epilogue.begin("join idle park sweep").record(&outcome, joinTask(idleParkSweep))
	epilogue.begin("join capacity service").record(&outcome, joinTask(capacityService))
	epilogue.begin("join availability service").record(&outcome, serviceResult(&availabilityOutcome, availabilityCollected, availabilityTask, "availability service failed"))
	epilogue.begin("join notification pruning").record(&outcome, func() async.Result[struct{}] {
		result, err := notificationPruning.Join(background)
		if err != nil {
			return errorResult(fmt.Errorf("notification pruning task panicked: %w", err))
		}
		return result
	}())
	epilogue.begin("join Jev notice publisher").record(&outcome, joinTask(jevNotices))
	epilogue.begin("join loopback HTTP API").record(&outcome, serviceResult(&apiOutcome, apiCollected, apiTask, "loopback HTTP API task failed"))
	if phoneTask != nil {
		epilogue.begin("join phone server").record(&outcome, joinTask(phoneTask))
	}

	clientStep := epilogue.begin("join daemon client tasks")
	clientTasks.AbortAll()
	for {
		result, joined := clientTasks.JoinNext(background)
		if !joined {
			break
		}
		if result.Err != nil && !errors.Is(result.Err, async.ErrAborted) {
			recordDaemonCleanup(&outcome, "join daemon client task", errorResult(result.Err))
		}
	}
	clientStep.record(&outcome, async.Result[struct{}]{})
	epilogue.begin("close decision log")
	state.closeDecisionLog()
	epilogue.begin("stop EC2 spot replacement service").record(&outcome, errorResult(func() error { ec2Replacement.stop(); state.setEc2ReplacementService(nil); return nil }()))
	epilogue.begin("cancel daemon lifecycle operations").record(&outcome, errorResult(state.cancelAndWaitLifecycles(background)))
	epilogue.begin("drain startup prompts").record(&outcome, errorResult(state.cancelAndJoinStartupPrompts(background)))
	epilogue.begin("join startup create recovery").record(&outcome, errorResult(state.joinStartupCreateRecovery(background)))
	if reconciliation != nil {
		epilogue.begin("join interrupted lifecycle reconciliation").record(&outcome, joinTask(reconciliation))
	}
	if tombstoneSweep != nil {
		epilogue.begin("join lost-session discard sweep").record(&outcome, joinTask(tombstoneSweep))
	}
	epilogue.begin("cancel session mirror sweep")
	cancelToken(mirrorSweepCancellation)
	epilogue.begin("join session mirror sweep").record(&outcome, joinTask(mirrorSweep))
	epilogue.begin("join checkpoint leftover sweep").record(&outcome, joinTask(checkpointSweep))
	epilogue.begin("join leftover staging sweep").record(&outcome, joinTask(stagingSweep))
	epilogue.begin("join host snapshot cache expiry").record(&outcome, joinTask(hostSnapshotCacheExpiry))
	for _, task := range interruptedCloseTasks {
		epilogue.begin("join interrupted close recovery").record(&outcome, joinTask(task))
	}
	epilogue.begin("shut down controller daemon session manager").record(&outcome, errorResult(managerShutdown.Shutdown(background)))
	shutdownJoinSet(missingTargetFollowups)
	epilogue.begin("drain role assignment sync").record(&outcome, errorResult(state.shutdownRoleSync(background)))
	// All producers, HTTP handlers and the Activity tracker have joined.
	// Finalize already accepted work before releasing the database writer.
	epilogue.begin("persist pending Activity").record(&outcome, errorResult(state.drainActivity()))
	epilogue.begin("release runtime resources")
	return outcome.Err
}

func (r *RuntimeState) recoverInterruptedSuspend(ctx, shutdown context.Context, sessionID string, deferred bool, startupHold *core.UpgradeWork) (bool, error) {
	var skipped bool
	report, err := runStartupRecovery(ctx, shutdown, deferred, startupHold, func(ctx context.Context, hold *core.UpgradeWork) error {
		var err error
		skipped, err = r.recoverSuspension(ctx, sessionID, hold)
		return err
	})
	if skipped {
		slog.Debug("startup recovery found no pending close", "session_id", sessionID)
	}
	return report && !skipped, err
}

func (r *RuntimeState) recoverInterruptedDestroy(ctx, shutdown context.Context, sessionID string, deferred bool, startupHold *core.UpgradeWork) (bool, error) {
	var skipped bool
	report, err := runStartupRecovery(ctx, shutdown, deferred, startupHold, func(ctx context.Context, hold *core.UpgradeWork) error {
		var err error
		skipped, err = r.recoverDestruction(ctx, sessionID, hold)
		return err
	})
	return report && !skipped, err
}

// runStartupRecovery reports only the final outcome. A handoff refusal made
// no mutation. If the drain lapses this daemon still owns the durable work.
// Gate closure or shutdown leaves it for the next daemon without a report.
func runStartupRecovery(ctx, shutdown context.Context, deferred bool, startupHold *core.UpgradeWork, attempt func(context.Context, *core.UpgradeWork) error) (bool, error) {
	defer startupHold.Release()
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	defer context.AfterFunc(shutdown, cancel)()
	if deferred && core.UpgradeWaitForStartupRecovery(ctx) != nil {
		return false, nil
	}
	for ctx.Err() == nil && shutdown.Err() == nil {
		err := attempt(ctx, startupHold)
		if err != nil && (ctx.Err() != nil || shutdown.Err() != nil) {
			return false, nil
		}
		if !isUpgradeHandoffRefusal(err) {
			return true, err
		}
		// A handoff waits for every startup hold. The next attempt takes
		// its own lifecycle admission, as it does after deferred startup.
		startupHold.Release()
		startupHold = nil
		if !core.UpgradeGate().WaitAfterDraining(ctx) {
			break
		}
	}
	return false, nil
}

// installRemovedHostNotice makes the controller's warnings about resources left
// on a removed SSH machine global notices of this runtime, for the browser as
// well as every other surface. The words name the machine and a count or key
// comment, never the stored host key, so the browser sees the same text. The
// returned function restores the previous reporter.
func (r *RuntimeState) installRemovedHostNotice() func() {
	return controller.InstallRemovedHostNotice(func(words l10n.Message) {
		r.pushNoticeWithPublicTextf(words, words)
	})
}
