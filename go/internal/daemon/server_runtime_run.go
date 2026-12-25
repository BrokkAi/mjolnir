// Port of mj-daemon/src/server_runtime/run.rs.

package daemon

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/netip"
	"os"
	"runtime"
	"strings"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/controller"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"github.com/BrokkAi/mjolnir/go/internal/profilecatalog"
	"github.com/BrokkAi/mjolnir/go/internal/server"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
	"github.com/BrokkAi/mjolnir/go/internal/wiretypes"
	"github.com/BrokkAi/mjolnir/go/internal/workerstaging"
)

// Logs how long each web viewer startup step took, and the total so far.
type startupSteps struct {
	started time.Time
	last    time.Time
}

// Rust: `StartupSteps::new`.
func newStartupSteps() startupSteps {
	now := time.Now()
	return startupSteps{started: now, last: now}
}

func (s *startupSteps) finished(step string) {
	now := time.Now()
	slog.Info("web viewer startup step finished",
		"step", step,
		"step_ms", uint64(now.Sub(s.last).Milliseconds()),
		"total_ms", uint64(now.Sub(s.started).Milliseconds()))
	s.last = now
}

func installCapturedRecords(controllerArg *controller.Controller, runtimeArg *wiretypes.RuntimeProjection) {
	controllerArg.State.Sessions = runtimeArg.Records
	controllerArg.State.Subagents = runtimeArg.Subagents
	controllerArg.State.EnvironmentOwners = runtimeArg.EnvironmentOwners
	controllerArg.State.ApplyLaunchPreferences(runtimeArg.Metadata.LaunchPreferences)
	controllerArg.State.OperatorPresence = runtimeArg.Metadata.OperatorPresence
	controllerArg.State.ContainerSizes = runtimeArg.Metadata.ContainerSizes
	controllerArg.State.MountHistory = runtimeArg.Metadata.MountHistory
}

// phoneActionDone is what a finished phone action reports to the control
// loop: its id, the session it held, and how it failed (nil when it did not).
type phoneActionDone struct {
	actionID  uint64
	sessionID *string
	failure   *phoneActionFailure
}

// forwarded is the outcome of a goroutine that runs one of the pieces of
// `start_api`'s task, with the panic it ended in, so that the task fails the
// way Rust's does when a future it polls panics.
type forwarded[T any] struct {
	value    T
	panicked *async.TaskPanic
}

// unwrap is the value, or the panic the goroutine ended in.
func (f forwarded[T]) unwrap() T {
	if f.panicked != nil {
		panic(f.panicked)
	}
	return f.value
}

// forward runs work on a goroutine of its own and delivers its outcome.
func forward[T any](work func() T) <-chan forwarded[T] {
	delivered := make(chan forwarded[T], 1)
	go func() {
		var outcome forwarded[T]
		defer func() {
			outcome.panicked = async.CapturePanic(recover())
			delivered <- outcome
		}()
		outcome.value = work()
	}()
	return delivered
}

// resultAnd is `Result::and`: the first error, else the second result.
func resultAnd(first error, second error) error {
	if first != nil {
		return first
	}
	return second
}

// cloneUpgradeWork is `Option<Work>::clone`.
func cloneUpgradeWork(work *core.UpgradeWork) *core.UpgradeWork {
	if work == nil {
		return nil
	}
	return work.Clone()
}

func startAPI(ctx context.Context, listener net.Listener, loopbackToken string, termination context.Context, workerCommandsTx sessionruntime.SessionManagerControl, daemonRuntime *RuntimeState, services services) (options server.ServerOptions, task *core.JoinHandle[async.Result[struct{}]], err error) {
	tcp, ok := listener.Addr().(*net.TCPAddr)
	if !ok {
		return server.ServerOptions{}, nil, fmt.Errorf("read the loopback API address: %s is not a TCP address", listener.Addr())
	}
	bind := netip.AddrPortFrom(tcp.AddrPort().Addr().Unmap(), uint16(tcp.Port))
	// The server's own token: a child of the daemon's.
	terminationCtx, terminationCancel := context.WithCancel(termination)
	started := false
	defer func() {
		if !started {
			terminationCancel()
		}
	}()
	daemonRevisions := daemonRuntime.revisions.subscribe()
	daemonRevisions.BorrowAndUpdate()
	apiBackend := services.Backend
	daemonRuntime.installReportBackend(apiBackend)
	projectSources := newPhoneProjectSources()
	initialStart := time.Now()
	initial, err := daemonRuntime.runtimePublication()
	logStartupPhase("publish initial session state", initialStart)
	if err != nil {
		return server.ServerOptions{}, nil, err
	}
	if config := initial.Metadata.Config.Get(); config != nil {
		daemonRuntime.setBrowserToolDisplay(client.BrowserToolDisplayFromAdvanced(&config.Advanced))
	}
	controllerArg := controller.Controller{
		Config: initial.Metadata.InstalledConfig(),
		State:  core.NewStateState(),
	}
	installCapturedRecords(&controllerArg, &initial)
	installedRuntimeConfig := initial.Metadata.Config
	workspaces := initial.Metadata.Workspaces

	browserRevisions := daemonRuntime.revisions.subscribe()
	browserRevisions.BorrowAndUpdate()
	viewerStart := time.Now()
	snapshotRx, err := daemonRuntime.subscribeBrowserViews()
	logStartupPhase("build initial viewer snapshot", viewerStart)
	if err != nil {
		return server.ServerOptions{}, nil, err
	}
	actionTx, actionRx := async.NewMpsc[server.ControllerRequest](32)
	// Captured before `options` is moved into the server.
	optionsSessionTTL := server.DefaultSessionTTL()
	activitySnapshots := snapshotRx.Clone()
	controlSnapshots := snapshotRx.Clone()
	options, err = server.NewServerOptions(
		bind,
		snapshotRx,
		daemonRuntime.browserConversations(),
		server.ServerRequests{ActionTx: actionTx},
		server.BrowserSource{
			Revisions:          daemonRuntime.revisions.subscribe(),
			WatchConversations: func() func() { _, release := daemonRuntime.acquireBrowserConversations(); return release },
			ProjectConversation: func(reqCtx context.Context, id string) (*client.WebBrowserTranscript, error) {
				return daemonRuntime.projectBrowserConversation(reqCtx, terminationCtx, id)
			},
			Views: func(cursor *wiretypes.RuntimeCursor) (server.BrowserViews, error) {
				return daemonRuntime.browserViews(cursor)
			},
		},
	)
	if err != nil {
		return server.ServerOptions{}, nil, err
	}
	options.Shutdown, options.ShutdownCancel = terminationCtx, terminationCancel
	options.DelegateImageBuildShutdown()
	// Keep signed-in phones and logged-out identities consistent across
	// restarts. Loading the signing key and revocations runs off this loop.
	if err := options.LoadCookieCredentials(ctx, targets.CookieKeyPath()); err != nil {
		return server.ServerOptions{}, nil, err
	}
	// The documented `/api/v1` surface authenticates with a persisted bearer
	// token and drives sessions through the daemon-side backend.
	token, err := server.LoadOrCreateAPIToken(server.APITokenPath())
	if err != nil {
		return server.ServerOptions{}, nil, err
	}
	if !daemonRuntime.apiCredential.Set(token) {
		return server.ServerOptions{}, nil, errors.New("API credential already initialized")
	}
	credential, _ := daemonRuntime.apiCredential.Get()
	options.SetAPIToken(credential)
	subagentBackend, err := subagentBackendOf(apiBackend)
	if err != nil {
		return server.ServerOptions{}, nil, err
	}
	options.SetSubagentBackend(subagentBackend)
	// A launch onto a target the daemon has no worker binary for is refused at
	// admission, from the configuration as it is on disk right now.
	options.SetWorkerSourceCheck(func(targetID string, bundleID *string) *string {
		loaded, err := controller.ControllerLoad()
		if err != nil {
			return nil
		}
		bundle := ""
		if bundleID != nil {
			bundle = *bundleID
		}
		template, err := controller.SessionTarget(&loaded.Config, bundle, targetID, core.ProcessExecutor{})
		if err != nil {
			return nil
		}
		problem, found := workerstaging.WorkerSourceProblem(template, core.ProcessExecutor{})
		if !found {
			return nil
		}
		return &problem
	})
	imageBuilds := options.ImageBuilds
	loopbackOptions := options
	loopbackOptions.SecureCookie = false
	loopbackOptions.SetLoopbackToken(loopbackToken)
	serve := viewerServerSpawn(func(serveCtx context.Context) error {
		return server.RunServerOnListener(serveCtx, loopbackOptions, listener)
	})
	conversationProjectionShutdown, conversationProjectionShutdownCancel := context.WithCancel(terminationCtx)
	projectionShutdown := conversationProjectionShutdown
	browserRuntime := daemonRuntime

	control := func() (failure error) {
		termination := terminationCtx
		defer daemonRevisions.Close()
		// Stored viewer state expires with the authentication that created it.
		// The sweep is hourly rather than on every request, because it is
		// housekeeping and nothing waits for it.
		pruneTicker := time.NewTicker(pruneTickInterval())
		defer pruneTicker.Stop()
		// tokio's interval completes its first tick at once.
		firstPrune := make(chan time.Time, 1)
		firstPrune <- time.Now()
		pruneTick := (<-chan time.Time)(firstPrune)
		clientStateRetention := optionsSessionTTL
		actionDone := async.NewUnbounded[phoneActionDone]()
		actionStarted := async.NewUnbounded[phoneActionStarted]()
		archiveJobs := async.NewJoinSet[async.Result[int]]()
		defer archiveJobs.AbortAll()
		operatorActivityJobs := async.NewJoinSet[struct{}]()
		activeActions := map[string]struct{}{}
		closingActions := map[string]uint64{}
		actionCancellations := map[uint64]phoneActionControl{}
		actionSessions := map[uint64]string{}
		actionReplies := pendingActionReplies{}
		defer actionReplies.releaseAll()
		launchWorkspaces := map[uint64]string{}
		conversationProjectionTx, conversationProjectionRx := async.NewMpsc[conversationProjectionResult](conversationProjectionChannelCapacity)
		conversationProjections := newConversationProjectionDispatcherWithGate(conversationProjectionTx, projectionShutdown, daemonRuntime.browserProjectionPermits())
		initialDisplay, initialDisplayRevision := daemonRuntime.browserToolDisplay()
		conversationProjections.setDisplay(initialDisplay, initialDisplayRevision)
		defer func() {
			// The loop owns the probes: every one still running stops.
			projectSources.Drop()
			projectSources.jobs.AbortAll()
		}()
		transcripts := initial.Transcripts
		browserDemandRx := daemonRuntime.browserConversationDemandWatch()
		defer browserDemandRx.Close()
		defer conversationProjections.clear(0)
		var activeDemandGen uint64
		syncDemand := func(demand browserConversationDemand) {
			if !demand.active {
				if activeDemandGen != 0 {
					conversationProjections.clear(0)
					activeDemandGen = 0
				}
				return
			}
			if demand.generation == activeDemandGen {
				return
			}
			conversationProjections.clear(demand.generation)
			activeDemandGen = demand.generation
			for id, tail := range transcripts.All() {
				if record := controllerArg.State.Sessions.GetShared(id); record != nil && record.State.IsActive() {
					conversationProjections.enqueue(tail)
				}
			}
		}
		syncDemand(browserDemandRx.BorrowAndUpdate())
	loop:
		for {
			projectSources.synchronize(&controllerArg)
			var projectJobsReady <-chan struct{}
			if !projectSources.jobs.IsEmpty() {
				projectJobsReady = projectSources.jobs.Ready()
			}
			var archiveReady <-chan struct{}
			if !archiveJobs.IsEmpty() {
				archiveReady = archiveJobs.Ready()
			}
			var operatorActivityReady <-chan struct{}
			if !operatorActivityJobs.IsEmpty() {
				operatorActivityReady = operatorActivityJobs.Ready()
			}
			var actionReady <-chan struct{}
			if operatorActivityJobs.Len() < 32 {
				actionReady = actionRx.Ready()
			}
			select {
			case <-termination.Done():
				break loop
			case <-projectJobsReady:
				resolved, collected := projectSources.jobs.TryJoinNext()
				if !collected {
					continue
				}
				if resolved.Err != nil {
					failure = fmt.Errorf("web project source task failed: %w", resolved.Err)
					break loop
				}
				if id, source, found := projectSources.complete(resolved.Value); found {
					daemonRuntime.installBrowserProjectSource(id, source)
				}
			case <-browserDemandRx.ChangedReady():
				if err := browserDemandRx.Changed(termination); err != nil {
					failure = feedStopped(termination.Err() != nil, "the browser demand feed stopped")
					break loop
				}
				syncDemand(browserDemandRx.BorrowAndUpdate())
			case <-daemonRevisions.ChangedReady():
				if err := daemonRevisions.Changed(termination); err != nil {
					failure = feedStopped(
						termination.Err() != nil,
						"the daemon stopped publishing runtime revisions to the phone server",
					)
					break loop
				}
				daemonRevisions.BorrowAndUpdate()
				published, err := daemonRuntime.runtimePublication()
				if err != nil {
					failure = err
					break loop
				}
				if activeDemandGen != 0 {
					for id, record := range controllerArg.State.Sessions.Changes(published.Records, deepEqualValues[core.SessionRecord]) {
						if record == nil || !record.State.IsActive() {
							conversationProjections.forget(id)
						} else if before := controllerArg.State.Sessions.GetShared(id); before == nil || !before.State.IsActive() {
							if tail := published.Transcripts.GetShared(id); tail != nil {
								conversationProjections.enqueue(tail)
							}
						}
					}
					for id, tail := range transcripts.Changes(published.Transcripts, wiretypes.SessionTailEqual) {
						if record := published.Records.GetShared(id); tail != nil && record != nil && record.State.IsActive() {
							conversationProjections.enqueue(tail)
						} else {
							conversationProjections.forget(id)
						}
					}
				}
				transcripts = published.Transcripts
				installCapturedRecords(&controllerArg, &published)
				if !installedRuntimeConfig.Equal(published.Metadata.Config, deepEqualValues[core.Config]) {
					controllerArg.Config = published.Metadata.InstalledConfig()
					installedRuntimeConfig = published.Metadata.Config
					display := client.BrowserToolDisplayFromAdvanced(&controllerArg.Config.Advanced)
					if revision, changed := daemonRuntime.setBrowserToolDisplay(display); changed {
						conversationProjections.setDisplay(display, revision)
						if activeDemandGen != 0 {
							conversationProjections.clear(activeDemandGen)
							for id, tail := range transcripts.All() {
								if record := controllerArg.State.Sessions.GetShared(id); record != nil && record.State.IsActive() {
									conversationProjections.enqueue(tail)
								}
							}
						}
					}
				}
				workspaces = published.Metadata.Workspaces
				runtime.Gosched()
			case <-conversationProjectionRx.Ready():
				projected, received, closed := conversationProjectionRx.TryRecv()
				if !received {
					if closed {
						failure = feedStopped(termination.Err() != nil, "the browser transcript projection feed stopped")
						break loop
					}
					continue
				}
				sessionActive := false
				if state, found := daemonRuntime.SessionState(projected.sessionID); found {
					sessionActive = state.IsActive()
				}
				if !sessionActive && projected.demandGeneration == activeDemandGen && activeDemandGen != 0 {
					conversationProjections.forget(projected.sessionID)
				}
				if sessionID, key, transcript, finished := conversationProjections.finish(projected, sessionActive && activeDemandGen != 0 && projected.demandGeneration == activeDemandGen); finished {
					if retryTail := daemonRuntime.installBrowserConversation(sessionID, key, transcript, projected.demandGeneration); retryTail != nil {
						conversationProjections.retryAfterRejection(sessionID, key, retryTail)
					}
				}
				// SessionManagerUpdates has a synchronous pending fast
				// path. Yield after each completion so a hot stream of
				// updates cannot monopolize this runtime worker.
				runtime.Gosched()
			case <-pruneTick:
				if pruneTick != pruneTicker.C {
					pruneTick = pruneTicker.C
				}
				// The hourly archive job runs independently of native polling.
				archiveAfterDays := controllerArg.Config.Sessionwiki.ArchiveAfterDays
				switch {
				case archiveAfterDays != nil && archiveJobs.IsEmpty():
					// A pass can take minutes, so it does not start
					// while a daemon upgrade is waiting; a later tick
					// runs it. The pass takes upgrade admission itself,
					// after its SessionWiki sync, which a handoff does
					// not wait for.
					if !core.UpgradeIsDraining() {
						days := *archiveAfterDays
						archiveJobs.Spawn(ctx, func(jobCtx context.Context) async.Result[int] {
							archived, err := daemonRuntime.archiveAgedSessions(jobCtx, days)
							return async.Result[int]{Value: archived, Err: err}
						})
					}
				case archiveAfterDays != nil:
					slog.Debug("the previous SessionWiki archive pass is still running; skipping this tick")
				}
				// Only rows whose client id names a phone are considered:
				// a terminal client's place in a conversation is not the
				// phone's to expire.
				upgradeTask, err := core.UpgradeActivity("phone client pruning")
				if err != nil {
					continue
				}
				goLogged("phone client pruning", func() {
					defer upgradeTask.Release()
					upgradeBlocking := upgradeTask.Clone()
					pruned, joinErr := core.SpawnBlocking(func() async.Result[int] {
						defer upgradeBlocking.Release()
						rows, err := store.PrunePhoneClientState(clientStateRetention)
						return async.Result[int]{Value: rows, Err: err}
					}).Join(context.Background())
					switch {
					case joinErr != nil:
						slog.Warn("phone viewer state pruning task failed", "error", joinErr)
					case pruned.Err != nil:
						slog.Warn("could not prune phone viewer state", "error", pruned.Err)
					case pruned.Value == 0:
					default:
						slog.Debug("pruned expired phone viewer state", "rows", pruned.Value)
					}
				})
			case <-archiveReady:
				job, collected := archiveJobs.TryJoinNext()
				if !collected {
					continue
				}
				switch {
				case job.Err != nil:
					slog.Warn("the SessionWiki archive task panicked", "error", job.Err)
				case job.Value.Err != nil:
					slog.Warn("the SessionWiki archive pass failed", "error", errorChainText(job.Value.Err))
				case job.Value.Value == 0:
				default:
					slog.Debug("the SessionWiki archive pass finished", "archived", job.Value.Value)
				}
			case <-operatorActivityReady:
				completed, collected := operatorActivityJobs.TryJoinNext()
				if collected && completed.Err != nil {
					slog.Warn("operator activity task failed", "error", completed.Err)
				}
			case <-actionReady:
				request, received, closed := actionRx.TryRecv()
				if !received {
					if closed {
						failure = feedStopped(termination.Err() != nil, "the phone HTTP server stopped delivering actions")
						break loop
					}
					continue
				}
				// A refresh nudges the daemon's capacity poller. It takes
				// no session slot and starts no lifecycle work, so it is
				// answered here rather than admitted as an action.
				switch action := request.Action.(type) {
				case server.ControllerActionRecordOperatorActivity:
					operatorActivityJobs.Spawn(ctx, func(jobCtx context.Context) struct{} {
						daemonRuntime.RecordOperatorActivity(jobCtx)
						request.Reply.Send(server.AcceptedOutcome())
						return struct{}{}
					})
					continue
				case server.ControllerActionCheckAvailability:
					var outcome server.ActionOutcome = server.AcceptedOutcome()
					if err := daemonRuntime.requestAvailabilityCheck(); err != nil {
						outcome = server.ActionOutcomeRefused{Refusal: core.RefusalUnusable(errorChainText(err))}
					}
					if !request.Reply.Send(outcome) {
						slog.Debug("availability check reply dropped after client disconnect")
					}
					continue
				case server.ControllerActionRefreshCapacity:
					targetID := action.TargetID
					known := false
					for _, target := range controlSnapshots.Borrow().Capacity {
						if target.ID == targetID {
							known = true
							break
						}
					}
					accepted := false
					if known {
						if feed := daemonRuntime.capacityFeed(); feed != nil {
							accepted = feed.requestRefresh()
						}
					}
					if known && !accepted {
						slog.Warn("phone capacity refresh rejected: poller stopped")
					}
					var outcome server.ActionOutcome
					switch {
					case accepted:
						outcome = server.AcceptedOutcome()
					case !known:
						outcome = server.ActionOutcomeRefused{Refusal: core.RefusalUnusablef("no target named %s is configured", targetID)}
					default:
						outcome = server.ActionOutcomeFailed{Reference: "capacity-poller"}
					}
					if !request.Reply.Send(outcome) {
						slog.Debug("phone capacity refresh reply dropped after client disconnect", "target_id", targetID)
					}
					runtime.Gosched()
					continue
				case server.ControllerActionRefreshQuota:
					profileID := action.ProfileID
					_, known := controllerArg.Config.EnabledProfile(profileID)
					if known {
						services.refreshQuotas()
					}
					var outcome server.ActionOutcome
					if known {
						outcome = server.AcceptedOutcome()
					} else {
						outcome = server.ActionOutcomeRefused{Refusal: core.RefusalUnusablef("no enabled profile named %s is configured", profileID)}
					}
					if !request.Reply.Send(outcome) {
						slog.Debug("phone quota refresh reply dropped after client disconnect", "profile_id", profileID)
					}
					runtime.Gosched()
					continue
				case server.ControllerActionCancel:
					var outcome server.ActionOutcome
					cancelled, err := daemonRuntime.cancelLifecycleOrDormantMove(ctx, action.SessionID)
					switch {
					case err != nil:
						outcome = server.ActionOutcomeRefused{Refusal: core.RefusalPrecondition(errorChainText(err))}
					case cancelled == cancelLifecycleOutcomeCancelledActive ||
						cancelled == cancelLifecycleOutcomeStartedDormantCancel ||
						cancelled == cancelLifecycleOutcomeCompletingDispatchReleased:
						outcome = server.AcceptedOutcome()
					case requestPhoneActionCancellation(action.SessionID, actionSessions, actionCancellations):
						outcome = server.AcceptedOutcome()
					default:
						outcome = server.ActionOutcomeNotCancellable{}
					}
					if !request.Reply.Send(outcome) {
						slog.Debug("phone cancellation reply dropped after client disconnect", "session_id", action.SessionID)
					}
					runtime.Gosched()
					continue
				case server.ControllerActionSuspend:
					if action.Interrupt {
						if _, closing := closingActions[action.SessionID]; !closing {
							requestPhoneActionCancellation(action.SessionID, actionSessions, actionCancellations)
						}
					}
				// A force close runs even while a graceful close for the
				// same session is still in flight; that stuck close is
				// exactly what it is meant to take over.
				case server.ControllerActionDestroy:
					requestPhoneActionCancellation(action.SessionID, actionSessions, actionCancellations)
				default:
				}
				sessionID, hasSession, refusal := admitPhoneAction(request.Action, activeActions, actionSessions, actionCancellations)
				if refusal != nil {
					if suspend, isSuspend := request.Action.(server.ControllerActionSuspend); isSuspend {
						slog.Info("suspend refused", "session_id", suspend.SessionID, "outcome", fmt.Sprintf("%v", refusal))
					}
					if !request.Reply.Send(refusal) {
						slog.Debug("phone action refusal reply dropped after client disconnect")
					}
					runtime.Gosched()
					continue
				}
				var heldSession *string
				if hasSession {
					held := sessionID
					heldSession = &held
				}
				action, reply := request.Action, request.Reply
				upgradeWork, admissionErr := phoneActionAdmission(action)
				if admissionErr != nil {
					if suspend, isSuspend := action.(server.ControllerActionSuspend); isSuspend {
						slog.Info("suspend refused", "session_id", suspend.SessionID, "error", admissionErr)
					}
					refusal, coded := core.RefusalOf(admissionErr)
					if !coded {
						refusal = core.RefusalUnusable(admissionErr.Error())
					}
					reply.Send(server.ActionOutcomeRefused{Refusal: refusal})
					continue
				}
				actionID := nextPhoneActionID()
				switch action := action.(type) {
				case server.ControllerActionSuspend:
					closingActions[action.SessionID] = actionID
				case server.ControllerActionDestroy:
					closingActions[action.SessionID] = actionID
				case server.ControllerActionNew:
					launchWorkspaceID := action.WorkspaceID
					if launchWorkspaceID == "" && len(workspaces) == 1 {
						launchWorkspaceID = workspaces[0].ID
					}
					launchWorkspaces[actionID] = launchWorkspaceID
				default:
				}
				actionControl := phoneActionControlForAction(action)
				actionCancellations[actionID] = actionControl
				if heldSession != nil {
					actionSessions[actionID] = *heldSession
				}
				var admissionReply *async.OneshotSender[server.ActionOutcome]
				if phoneActionAnswersItself(action) {
					admissionReply = reply
				} else {
					actionReplies.accept(actionID, action, reply, upgradeWork)
				}
				noticeAction := phoneNoticeNone
				switch action.(type) {
				case server.ControllerActionSetConfig:
					noticeAction = phoneNoticeConfigurationChange
				case server.ControllerActionInterruptTurn, server.ControllerActionInterruptAll:
					noticeAction = phoneNoticeCancellation
				case server.ControllerActionCancelShell:
					noticeAction = phoneNoticeShellCancellation
				case server.ControllerActionRemoveQueuedPrompt:
					noticeAction = phoneNoticeQueuedPromptRemoval
				case server.ControllerActionRespondElicitation:
					noticeAction = phoneNoticeAnswer
				default:
				}
				var lifecycleFailureKind core.SessionFailureKind
				// Admitted Suspend failures belong to the lifecycle
				// supervisor; an unaccepted phone request owns no close.
				if _, destroy := action.(server.ControllerActionDestroy); destroy {
					lifecycleFailureKind = core.SessionFailureDestruction
				}
				spawnPhoneAction(ctx, phoneActionSpawn{
					action:               action,
					actionID:             actionID,
					control:              actionControl,
					sessionID:            heldSession,
					upgradeWork:          upgradeWork,
					admissionReply:       admissionReply,
					noticeAction:         noticeAction,
					lifecycleFailureKind: lifecycleFailureKind,
					sessions:             workerCommandsTx,
					daemonRuntime:        daemonRuntime,
					started:              actionStarted,
					done:                 actionDone,
				})
			case <-actionStarted.Ready():
				startedAction, received, _ := actionStarted.TryRecv()
				if !received {
					runtime.Gosched()
					continue
				}
				publishPhoneActionStart(startedAction, activeActions, actionSessions, actionCancellations, &actionReplies, daemonRuntime)
			case <-actionDone.Ready():
				completed, received, closed := actionDone.TryRecv()
				if !received {
					if closed {
						failure = feedStopped(termination.Err() != nil, "the phone action pipeline stopped reporting completions")
						break loop
					}
					continue
				}
				actionID := completed.actionID
				delete(actionCancellations, actionID)
				sessionID := completed.sessionID
				if owned, found := actionSessions[actionID]; found {
					delete(actionSessions, actionID)
					sessionID = &owned
				}
				for id, closingID := range closingActions {
					if closingID == actionID {
						delete(closingActions, id)
					}
				}
				if sessionID != nil {
					ownedElsewhere := false
					for _, active := range actionSessions {
						if active == *sessionID {
							ownedElsewhere = true
							break
						}
					}
					if !ownedElsewhere {
						delete(activeActions, *sessionID)
					}
				}
				// A `new` that failed before publishing a session never
				// reached the arm that answers it, so its phone is still
				// waiting for a reply it can act on. A failure that named
				// a reason the caller can fix answers with that reason;
				// every other one answers generically and points at the
				// log entry below.
				reference := actionReference(actionID)
				var outcome server.ActionOutcome
				if completed.failure == nil {
					outcome = server.ActionOutcomeAccepted{ID: clonedPointer(sessionID)}
				} else {
					outcome = completed.failure.outcome(reference)
				}
				actionReplies.resolve(actionID, outcome)
				var launchFailure *server.ViewerLaunchFailure
				if workspaceID, launched := launchWorkspaces[actionID]; launched {
					delete(launchWorkspaces, actionID)
					closing := false
					if sessionID != nil {
						_, closing = closingActions[*sessionID]
					}
					if completed.failure != nil && !closing {
						detail := completed.failure.detail
						launchFailure = &server.ViewerLaunchFailure{
							CreatedAtMs: time.Now().UnixMilli(),
							ID:          reference,
							WorkspaceID: workspaceID,
							SessionID:   clonedPointer(sessionID),
							Error:       &detail,
						}
					}
				}
				if completed.failure != nil {
					attributes := []any{"action_id", actionID, "reference", reference, "error", completed.failure.detail}
					if sessionID != nil {
						attributes = append(attributes, "session_id", *sessionID)
					}
					slog.Warn("phone action failed", attributes...)
				}
				var recordedError *string
				if completed.failure != nil {
					detail := completed.failure.detail
					recordedError = &detail
				}
				daemonRuntime.recordBrowserAction(sessionID, recordedError, launchFailure)
				requestDaemonControllerReload(daemonRuntime, "phone action completion")
			}
		}
		shutdownJoinSet(operatorActivityJobs)
		// Every exit stops in-flight work, whether it was asked for or forced.
		profilecatalog.CancelAll()
		for _, actionControl := range actionCancellations {
			actionControl.stopForServerShutdown()
		}
		return failure
	}

	task = core.Spawn(func() async.Result[struct{}] {
		// The server task is dropped with this one.
		defer serve.Drop()
		// The recorder runs beside the server, never as an arm of this select:
		// a recording failure must not end the control loop and take the API down
		// with it (issue 1117).
		recorderCtx, stopRecorder := context.WithCancel(ctx)
		recorder := core.Spawn(func() error {
			return recordActivityStream(recorderCtx, activitySnapshots, func(changed []struct {
				V0 string
				V1 core.ApiActivityState
			}, recordedAtMs int64) error {
				updates := make([]store.APIActivityUpdate, len(changed))
				for i, entry := range changed {
					updates[i] = store.APIActivityUpdate{SessionID: entry.V0, Activity: entry.V1}
				}
				return store.RecordAPIActivities(updates, recordedAtMs)
			})
		})
		browserCtx, stopBrowser := context.WithCancel(ctx)
		browserViews := forward(func() error {
			return browserRuntime.followBrowserViews(browserCtx, browserRevisions)
		})
		controlDone := forward(control)
		var result error
		listenerStopped := false
		select {
		case outcome := <-controlDone:
			result = outcome.unwrap()
		case <-serve.value.Done():
			terminationCancel()
			serveResult := serve.stopped(ctx)
			controlResult := (<-controlDone).unwrap()
			result, listenerStopped = resultAnd(serveResult, controlResult), true
		case outcome := <-browserViews:
			terminationCancel()
			browserResult := outcome.unwrap()
			controlResult := (<-controlDone).unwrap()
			result = resultAnd(browserResult, controlResult)
		}
		terminationCancel()
		stopBrowser()
		browserRevisions.Close()
		stopRecorder()
		if _, err := recorder.Join(context.Background()); err != nil {
			slog.Warn("native API activity recorder panicked", "error", err)
		}
		conversationProjectionShutdownCancel()
		var listenerResult error
		if !listenerStopped {
			listenerResult = serve.stopped(ctx)
		}
		imageBuilds.Finish(context.WithoutCancel(ctx))
		return async.Result[struct{}]{Err: resultAnd(result, listenerResult)}
	})
	started = true
	return options, task, nil
}

// phoneActionSpawn is what one admitted phone action carries into the task
// that runs it.
type phoneActionSpawn struct {
	action   server.ControllerAction
	actionID uint64
	control  phoneActionControl
	// sessionID is the session the action holds, if any.
	sessionID *string
	// upgradeWork is the daemon-upgrade admission the action holds until it
	// ends, or nil.
	upgradeWork    *core.UpgradeWork
	admissionReply *async.OneshotSender[server.ActionOutcome]
	// noticeAction names the action in the conversation notice of its
	// failure; phoneNoticeNone for an action that records none.
	noticeAction phoneNoticeAction
	// lifecycleFailureKind is the kind of failure a failed close records,
	// or empty.
	lifecycleFailureKind core.SessionFailureKind
	sessions             sessionruntime.SessionManagerControl
	daemonRuntime        *RuntimeState
	started              *async.Unbounded[phoneActionStarted]
	done                 *async.Unbounded[phoneActionDone]
}

// publishPhoneActionStart handles the publication event on the phone control loop.
func publishPhoneActionStart(startedAction phoneActionStarted, activeActions map[string]struct{}, actionSessions map[uint64]string, actionCancellations map[uint64]phoneActionControl, actionReplies *pendingActionReplies, daemonRuntime *RuntimeState) {
	startedSessionID := startedAction.sessionID
	// Registration turned review off for a session it cannot
	// review; tell whoever asked for it.
	var startedNotices []string
	if startedAction.reviewNotice != nil {
		startedNotices = append(startedNotices, *startedAction.reviewNotice)
	}
	if startedAction.capacityWarning != nil {
		startedNotices = append(startedNotices, *startedAction.capacityWarning)
	}
	var startedNotice *string
	if len(startedNotices) != 0 {
		joined := strings.Join(startedNotices, "\n")
		startedNotice = &joined
	}
	var publication error
	if _, known := actionCancellations[startedAction.actionID]; !known {
		publication = errors.New("phone action completed before its provisional session was published")
	} else {
		publication = trackStartedPhoneSession(activeActions, actionSessions, startedAction.actionID, startedSessionID)
	}
	if publication == nil {
		requestDaemonControllerReload(daemonRuntime, "new session publication")
	}
	if publication != nil {
		if actionControl, found := actionCancellations[startedAction.actionID]; found {
			actionControl.requestCancelForFailure(publication.Error())
		}
	}
	// The phone asked for a session, and now there is one to
	// point at: that is what its request was waiting for.
	var outcome server.ActionOutcome
	if publication == nil {
		outcome = server.ActionOutcomeAccepted{ID: &startedSessionID, Notice: startedNotice}
	} else {
		// Publication fails only for reasons this loop
		// words itself -- a race for the new session, or
		// an action that ended first -- so the text is
		// already safe and specific enough to send.
		outcome = server.ActionOutcomeRefused{Refusal: core.RefusalPrecondition(publication.Error())}
	}
	actionReplies.resolve(startedAction.actionID, outcome)
	if !startedAction.published.Send(async.Result[struct{}]{Err: publication}) {
		slog.Debug("phone new-session publication reply dropped after client disconnect", "action_id", startedAction.actionID)
	}
}

// phoneActionAdmission is the handoff admission a phone action holds until it
// ends, or nil. A lifecycle request holds none: its registration owns
// admission, refuses it while a handoff drains, and gives it up while its
// resumable work runs, so a hold kept here while the action waits for the
// lifecycle would keep the handoff waiting for the lifecycle that waits for
// the handoff (#2560). A destroy holds admission as a destroy from the moment
// it is accepted, so a stop right after "accepted" waits for it (#1191).
func phoneActionAdmission(action server.ControllerAction) (*core.UpgradeWork, error) {
	switch action := action.(type) {
	case server.ControllerActionSetOperatorAway:
		return core.UpgradeActivity("operator away setting")
	case server.ControllerActionMove, server.ControllerActionResume, server.ControllerActionSuspend, server.ControllerActionRestart:
		return nil, nil
	case server.ControllerActionNew:
		// Registration holds "session admission"; the create wait holds no daemon work.
		return nil, nil
	case server.ControllerActionDestroy:
		return core.UpgradeDestroyActivity(action.SessionID)
	default:
		return core.UpgradeActivity("web action")
	}
}

// phoneActionAnswersItself reports whether the action's task sends its reply:
// a lifecycle once the daemon has accepted it, which may be a refusal, so a
// client is never told a request was accepted that a handoff then refused.
// Other actions are answered by the control loop (pendingActionReplies).
func phoneActionAnswersItself(action server.ControllerAction) bool {
	switch action.(type) {
	case server.ControllerActionSuspend, server.ControllerActionMove, server.ControllerActionResume,
		server.ControllerActionRestart, server.ControllerActionPushSubscribe, server.ControllerActionPushRenew,
		server.ControllerActionPushUnsubscribe, server.ControllerActionPushTest,
		server.ControllerActionUpgradeContainer:
		return true
	default:
		return false
	}
}

// spawnPhoneAction runs an admitted phone action without blocking the control loop.
func spawnPhoneAction(ctx context.Context, spawn phoneActionSpawn) {
	// The action outlives the control loop's turn, and a daemon shutdown
	// stops it through its control, not through this context.
	actionCtx := context.WithoutCancel(ctx)
	goLogged("phone action", func() {
		defer spawn.upgradeWork.Release()
		upgradeBlocking := cloneUpgradeWork(spawn.upgradeWork)
		admissionReply := spawn.admissionReply
		failure, joinErr := core.SpawnBlocking(func() *phoneActionFailure {
			defer upgradeBlocking.Release()
			result := runPhoneAction(actionCtx, &spawn, &admissionReply)
			var failure *phoneActionFailure
			if result != nil {
				of := phoneActionFailureOf(result)
				failure = &of
			}
			if admissionReply != nil {
				var outcome server.ActionOutcome = server.AcceptedOutcome()
				if failure != nil {
					outcome = failure.outcome(actionReference(spawn.actionID))
				}
				admissionReply.Send(outcome)
			}
			return failure
		}).Join(context.Background())
		if joinErr != nil {
			// The reply of a task that died is dropped, as the closure that
			// owned it is in Rust.
			if admissionReply != nil {
				admissionReply.Drop()
			}
			internal := phoneActionFailureInternal(fmt.Sprintf("phone action task failed: %v", joinErr))
			failure = &internal
		}
		if failure != nil && spawn.lifecycleFailureKind != "" && spawn.sessionID != nil {
			spawn.daemonRuntime.recordLifecycleFailure(actionCtx, *spawn.sessionID, actionReference(spawn.actionID), &lifecycleFailure{
				detail:  failure.detail,
				refusal: failure.refusal,
				reason:  failure.reason,
			}, spawn.lifecycleFailureKind)
		}
		var noticeSession string
		var noticeWords l10n.Message
		notices := failure != nil && spawn.noticeAction != phoneNoticeNone && spawn.sessionID != nil
		if notices {
			noticeSession = *spawn.sessionID
			noticeWords = failure.conversationNotice(spawn.noticeAction, spawn.actionID)
		}
		// Commit the notice's identity before the action result
		// becomes visible, so a following action cannot leave
		// only an in-memory sentence behind.
		pendingNotice := false
		if notices {
			persisted, joinErr := core.SpawnBlocking(func() error {
				_, err := store.EnqueueSessionNoticeOf(noticeSession, noticeWords)
				return err
			}).Join(context.Background())
			switch {
			case joinErr != nil:
				slog.Warn("could not persist failed session action notice", "error", joinErr)
			case persisted != nil:
				slog.Warn("could not persist failed session action notice", "error", errorChainText(persisted))
			default:
				pendingNotice = true
			}
		}
		if err := spawn.done.Send(phoneActionDone{actionID: spawn.actionID, sessionID: spawn.sessionID, failure: failure}); err != nil {
			slog.Debug("phone action finished after the server stopped", "action_id", spawn.actionID, "error", err)
		}
		if notices {
			if !pendingNotice {
				// The store refused the row; keep the old best
				// effort rather than dropping the sentence.
				recorded := func() error {
					session, err := spawn.sessions.Session(actionCtx, noticeSession)
					if err != nil {
						return err
					}
					commandID, err := core.NewCommandID("action-notice")
					if err != nil {
						return err
					}
					_, err = session.Submit(actionCtx, commandID, core.RecordNoticeOf(noticeWords))
					return err
				}()
				if recorded != nil {
					slog.Warn("could not record failed session action in conversation", "session_id", noticeSession, "error", errorChainText(recorded))
				}
			}
			spawnPendingNoticeDelivery(spawn.daemonRuntime, noticeSession)
		}
	})
}

// runPhoneAction is the body one phone action runs on the blocking pool.
// A lifecycle action (Move, Resume, Suspend, Restart) acknowledges its admission reply
// once the daemon accepted it, so `admissionReply` is cleared there.
func runPhoneAction(ctx context.Context, spawn *phoneActionSpawn, admissionReply **async.OneshotSender[server.ActionOutcome]) error {
	control := &spawn.control
	if control.cancelled.Load() {
		return errors.New("phone action cancelled")
	}
	// Move admission can probe an uncached host and load the
	// store. Keep that preparation off the control loop,
	// but refuse it before acknowledging the request.
	var lifecycle *startedLifecycle
	switch action := spawn.action.(type) {
	case server.ControllerActionDestroy:
		started, err := spawn.daemonRuntime.startDestroySessionWithPreparation(
			ctx, action.SessionID, controller.BranchDispositionKeep, lifecycleKindForceDestroy, destroyRequestAccepted, false, control.lifecycle)
		if err != nil {
			return err
		}
		_, err = waitStartedLifecycle(ctx, started)
		return err
	case server.ControllerActionMove:
		if control.lifecycle == nil {
			panic("Move has a lifecycle control")
		}
		move, err := spawn.daemonRuntime.startMoveSession(ctx, *action.Request, *control.lifecycle)
		if err != nil {
			return err
		}
		lifecycle = &move
	case server.ControllerActionResume:
		if control.lifecycle == nil {
			panic("Resume has a lifecycle control")
		}
		request := client.ResumeSessionRequest{
			SessionID:        action.SessionID,
			WorkspaceID:      action.WorkspaceID,
			ProfileID:        action.ProfileID,
			TargetTemplateID: action.TargetID,
			AdditionalMounts: action.AdditionalMounts,
			DiscardQueue:     action.Queue == core.ResumeQueueDispositionDiscard,
		}
		if action.ResourceAllocation != nil {
			request.ResourceAllocation = *action.ResourceAllocation
		}
		resume, err := spawn.daemonRuntime.startResumeSession(ctx, request, *control.lifecycle)
		if err != nil {
			return err
		}
		lifecycle = &resume
	case server.ControllerActionSuspend:
		if control.lifecycle == nil {
			panic("Suspend has a lifecycle control")
		}
		suspend, err := spawn.daemonRuntime.startSuspendSessionControlled(ctx, action.SessionID, core.SuspendConsent{
			Interrupt:           action.Interrupt,
			DiscardUntracked:    action.DiscardUntracked,
			AbortOperations:     action.AbortOperations,
			WithoutCheckpoint:   action.WithoutCheckpoint,
			ConfirmNoCheckpoint: action.ConfirmNoCheckpoint,
			HistoryOnly:         action.HistoryOnly,
		}, *control.lifecycle)
		if err != nil {
			return err
		}
		lifecycle = &suspend
	case server.ControllerActionRestart:
		if control.lifecycle == nil {
			panic("Restart has a lifecycle control")
		}
		restart, err := spawn.daemonRuntime.startRestartSession(ctx, action.SessionID, action.AcknowledgeContainerRecreation, control.lifecycle)
		if err != nil {
			return err
		}
		lifecycle = &restart
	default:
	}
	if lifecycle != nil {
		// Dropping the started lifecycle gives its watches back.
		defer lifecycle.acceptance.Close()
		defer lifecycle.result.Close()
		if _, err := lifecycle.confirmAcceptance(ctx); err != nil {
			return err
		}
		if *admissionReply != nil {
			(*admissionReply).Send(server.AcceptedOutcome())
			*admissionReply = nil
		}
		outcome, err := lifecycle.wait(ctx)
		if err != nil {
			return err
		}
		return finishPhoneLifecycle(outcome)
	}
	operationController, err := controller.ControllerLoad()
	if err != nil {
		return err
	}
	return applyPhoneAction(
		ctx,
		&operationController,
		phoneActionServices{sessions: &spawn.sessions, daemonRuntime: spawn.daemonRuntime},
		spawn.action,
		spawn.actionID,
		spawn.started,
		control,
	)
}

func servePhone(ctx context.Context, args ServerArgs, options server.ServerOptions, daemonRuntime *RuntimeState) error {
	startup := newStartupSteps()
	termination := options.Shutdown
	resolved, err := resolveServerArgs(ctx, args, termination)
	if err != nil {
		return err
	}
	startup.finished("resolve server arguments and TLS")
	bind := resolved.bind
	options.Bind = bind
	renewalCancellation, cancelRenewal := context.WithCancel(termination)
	defer cancelRenewal()
	var renewalTask *core.JoinHandle[struct{}]
	// Publish a pin only for a certificate the operator configured. A
	// Tailscale certificate chains to a public CA and renews in place, so a
	// pin taken now would go stale while ordinary verification keeps working.
	var certificateSHA256 *string
	switch {
	case resolved.tlsFiles != nil:
		cert, key := resolved.tlsFiles.V0, resolved.tlsFiles.V1
		if resolved.tailscale == nil {
			pem, err := os.ReadFile(cert)
			if err != nil {
				return fmt.Errorf("read web viewer TLS certificate %s: %s", cert, core.IOErrorDisplay(err))
			}
			pin, err := server.ServedCertificateSha256(pem)
			if err != nil {
				return err
			}
			certificateSHA256 = &pin
		}
		rustls, err := loadReloadableTLS(cert, key)
		if err != nil {
			return fmt.Errorf("load web viewer TLS certificate: %w", err)
		}
		options.SetTLSConfig(rustls.config())
		if resolved.tailscale != nil {
			renewalTask = spawnTailscaleCertRenewer(*resolved.tailscale, rustls, renewalCancellation)
		}
	case bind.Addr().IsLoopback():
		options.SecureCookie = false
	default:
		return errors.New("non-loopback web viewer requires TLS")
	}
	fallbackReason := resolved.fallbackReason
	var qrLoginURL *string
	if fallbackReason == nil && strings.HasPrefix(resolved.viewerURL, "https://") {
		encoded := core.FormURLEncode(options.LoginToken())
		url := fmt.Sprintf("%s/auth/login?token=%s", strings.TrimRight(resolved.viewerURL, "/"), encoded)
		qrLoginURL = &url
	}
	startup.finished("load TLS certificate")
	ready := client.WebViewerAccessReady{
		ViewerURL:         resolved.viewerURL,
		ViewerCode:        options.ViewerCode(),
		QrLoginURL:        qrLoginURL,
		FallbackReason:    fallbackReason,
		CertificateSha256: certificateSHA256,
		LocalAddress:      nil,
	}

	result := Serve(ctx, options, ready, daemonRuntime.WebViewer, func(access client.WebViewerAccess) {
		daemonRuntime.PublishWebAccess(access)
	})
	cancelRenewal()
	if renewalTask != nil {
		if _, err := renewalTask.Join(context.Background()); err != nil {
			slog.Warn("Tailscale certificate renewal task failed", "error", err)
		}
	}
	return result
}

// The viewer's HTTP server, running on a task of its own.
//
// The listener must not share a task with the control loop above: whatever
// the loop is doing during one of its turns, a server polled by the same
// `select!` cannot accept a connection until that turn ends. A cheap read
// such as `GET /api/v1/sessions` then waits for unrelated work — the stall
// reported in issue 1061, where a list request timed out at ten seconds
// while a session was provisioning and answered instantly on the next try.
// On its own task the listener is scheduled independently, so a slow turn in
// the control loop can only make an answer stale, never late.
type viewerServer struct {
	value *core.JoinHandle[async.Result[struct{}]]
	// abort is Rust's `JoinHandle::abort`, run when the server is dropped.
	abort context.CancelFunc
}

// Rust: `ViewerServer::spawn`.
func viewerServerSpawn(serverArg func(ctx context.Context) error) viewerServer {
	ctx, abort := context.WithCancel(context.Background())
	return viewerServer{
		value: core.Spawn(func() async.Result[struct{}] {
			return async.Result[struct{}]{Err: serverArg(ctx)}
		}),
		abort: abort,
	}
}

// Resolves when the server stops on its own, with whatever it stopped
// for. A panicked server is a failure rather than a silent exit.
func (v *viewerServer) stopped(ctx context.Context) error {
	result, err := v.value.Join(ctx)
	if err != nil {
		if ctx.Err() != nil && errors.Is(err, ctx.Err()) {
			return err
		}
		return fmt.Errorf("the web viewer task failed: %w", err)
	}
	return result.Err
}

// Rust: `Drop::drop`.
func (v *viewerServer) Drop() {
	v.abort()
}
