// Port of mj-cli/src/dashboard.rs: run_dashboard_for_workspace and
// DashboardContext::open.
//
// The dashboard's loop and the opening of the context it runs on. Rust's
// tokio::select! becomes a wait over channels plus one goroutine per wait
// that is a function (the feeds, the persistence tasks, the chat pump); see
// loopArms.

package cli

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"runtime"
	"strings"
	"sync"
	"time"

	tea "charm.land/bubbletea/v2"

	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/chat"
	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/controller"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/daemonfeed"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"github.com/BrokkAi/mjolnir/go/internal/mjimport"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
	"github.com/BrokkAi/mjolnir/go/internal/tui"
	"github.com/BrokkAi/mjolnir/go/internal/wiretypes"
)

// loopArmResult is what one function-shaped wait of the loop produced:
// apply runs its arm on the loop, or is nil when the wait was cancelled
// before it received anything.
type loopArmResult struct {
	name  string
	apply func()
}

// loopArms runs the loop's waits that are functions rather than channels,
// one goroutine each, for one pass. The first to finish wakes the loop; the
// rest are cancelled and waited for before the loop touches its state
// again, and anything one had already received is kept by its apply. Rust's
// select! drops the losing futures, which are cancel safe; a goroutine
// cannot be dropped, so what it took is delivered instead of lost.
type loopArms struct {
	ctx     context.Context
	results chan loopArmResult
	running sync.WaitGroup
}

func newLoopArms(ctx context.Context) *loopArms {
	// One slot per arm the loop can start, so no finished wait blocks.
	return &loopArms{ctx: ctx, results: make(chan loopArmResult, 32)}
}

func (a *loopArms) start(name string, wait func(ctx context.Context) func()) {
	a.running.Add(1)
	go func() {
		defer a.running.Done()
		a.results <- loopArmResult{name: name, apply: wait(a.ctx)}
	}()
}

// finish waits for every arm to end and hands back what the ones that did
// not win received.
func (a *loopArms) finish() []loopArmResult {
	a.running.Wait()
	var rest []loopArmResult
	for {
		select {
		case result := <-a.results:
			if result.apply != nil {
				rest = append(rest, result)
			}
		default:
			return rest
		}
	}
}

// startFeedArm waits on feed, paced by gate, when it is open. stashed is
// whether an earlier pass already holds a message the drain has not taken:
// that feed is ready at once, as its channel would be in Rust, and its wait
// must not take a second message over the first.
func startFeedArm[T any](arms *loopArms, name string, gate *time.Time, feed *daemonfeed.Feed[T], stashed map[string]bool) {
	if !feed.IsOpen() {
		return
	}
	if stashed[name] {
		arms.start(name, func(ctx context.Context) func() {
			if _, err := paced(ctx, gate, func(context.Context) struct{} { return struct{}{} }); err != nil {
				return nil
			}
			return func() {}
		})
		return
	}
	arms.start(name, func(ctx context.Context) func() {
		var message T
		var ok bool
		if _, err := paced(ctx, gate, func(ctx context.Context) struct{} {
			message, ok = feed.Wait(ctx)
			return struct{}{}
		}); err != nil {
			return nil
		}
		if !ok && ctx.Err() != nil {
			// Cancelled, not closed: nothing was taken.
			return nil
		}
		return func() {
			if feed.Accept(message, ok) {
				stashed[name] = true
			}
		}
	})
}

// runDashboardForWorkspace runs the dashboard over loaded until the person
// quits, detaches, or an upgraded daemon asks the terminal to restart.
func runDashboardForWorkspace(ctx context.Context, loaded loadedDashboard, screen *dashboardScreen, openWorkspaceManager bool, goStart *dashboardGo, daemonPresence *async.WatchCell[DaemonPresence], daemonBuild *async.WatchCell[string], resume *upgradeResume, updateNotice controller.StartupUpdateNotice, hooks DaemonHooks) (exit dashboardExit, runErr error) {
	// The loop's scheduler statistics are the OS thread's, and Rust's loop
	// never leaves the main thread; see dashboard_loop_stalls.go.
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	c, err := openDashboardContext(loaded, screen.terminal, screen.events, daemonPresence, daemonBuild, hooks)
	if err != nil {
		// Rust moves the terminal guard into open, which drops it on failure.
		screen.terminal.close()
		return nil, err
	}
	closeAndReport := c.terminalHandback()
	defer closeAndReport()
	// Dropping the context drops its startup prompts, which stops every
	// mailbox and outcome poll and releases every held quit guard.
	defer c.startupPrompts.release()
	termination := screen.termination
	c.splash = screen.splash
	automaticSetup := resume == nil && goStart == nil && !openWorkspaceManager
	if resume != nil {
		c.restoreUpgrade(ctx, *resume)
	}
	if automaticSetup {
		// First-run setup decides whether this is a new installation from
		// whether the configuration is empty, so nothing else may add to it
		// first.
		c.dashboard.HoldAvailabilityCheck()
		spawnFirstRunSetup(c.dashboardIoTx, c.criticalOperations)
	}
	var restartExecutable *UpgradeTarget
	if goStart == nil {
		launch, err := core.SpawnBlocking(launchRepositoryTopLevel).Join(ctx)
		if err != nil {
			return nil, l10n.Errorf("find the repository mj was started in: %w", err)
		}
		c.dashboard.SetLaunchProjectDirectory(launch)
	}
	if goStart != nil {
		type savedModes struct {
			modes []tui.GoMode
			err   error
		}
		saved, err := core.SpawnBlocking(func() savedModes {
			modes, err := savedWorkspaceModes()
			return savedModes{modes: modes, err: err}
		}).Join(ctx)
		if err != nil {
			return nil, l10n.Errorf("load project workspace settings task failed: %w", err)
		}
		if saved.err != nil {
			return nil, saved.err
		}
		c.dashboard.RegisterGoWorkspaces(saved.modes)
		c.cancelStartupSession()
		// The daemon holds every record, stopped ones included, so it
		// chooses the session to start in.
		var startup *core.SessionRecord
		if workspaceID, ok := c.dashboard.ActiveWorkspaceID(); ok {
			startup, err = goStartupRecord(ctx, c.dashboard, workspaceID, goStart.mode.LastSessionID)
			if err != nil {
				return nil, err
			}
		}
		action := c.dashboard.BeginGo(goStart.mode, goStart.setup, startup)
		if err := applyDashboardAction(ctx, c, action); err != nil {
			return nil, err
		}
	}
	if openWorkspaceManager {
		action := c.dashboard.BeginWorkspaceManager()
		if err := applyDashboardAction(ctx, c, action); err != nil {
			return nil, err
		}
	}
	// Two things a first launch may have to say, and inside tmux it has
	// both: that the multiplexer takes ctrl+b before the dashboard sees it,
	// and that the prefix leads to the key list and the command list. They
	// queue rather than write the notice bar here, because this launch may
	// still be opening a restored conversation and reporting on that; a hint
	// written over those reports would be recorded as shown without ever
	// being drawn.
	hints := newPendingHints(seenHintsLoad())
	prefix := c.dashboard.Keybinds().PrefixLabel()
	if multiplexer, ok := multiplexerName(); ok && prefix == core.DefaultPrefix {
		hints.queue(hintPrefixCollision, l10n.F(
			"%s is %s's prefix too: press it twice, or set [keys] prefix.", prefix, multiplexer))
	}
	hints.queue(hintPrefixKeys, l10n.F("Press %s ? for every key and %s : for every command.", prefix, prefix))
	// The first clock tick is a period away rather than immediate, and a
	// tick that was gated off does not fire a burst to catch up when it
	// comes back: a Ticker keeps at most one.
	clockTick := time.NewTicker(dashboardClockTick)
	defer clockTick.Stop()
	animationTicker := time.NewTicker(animationTick)
	defer animationTicker.Stop()
	// Only read while a held pointer sits at a scrollable surface's edge,
	// so an idle dashboard never acts on it.
	autoscrollTick := time.NewTicker(selectionAutoscrollTick)
	defer autoscrollTick.Stop()
	splashTick := time.NewTicker(splashFrame)
	defer splashTick.Stop()

	// A wakeup applies what it brought and marks the surface out of date;
	// the pacer decides when a frame shows it. The renderer writes only the
	// cells that differ, but building a frame costs the same whatever moved,
	// so background updates share one frame per interval while input is
	// drawn at once. The first frame is drawn before anything is awaited.
	pacer := newFramePacer(frameInterval)
	pacer.markUrgent()
	// The watches wake on a send after their channel was taken, so the
	// channels are taken once and renewed only after each wake.
	presenceReader, presenceChanged := c.openDaemonPresence()
	daemonBuildChanged := c.daemonBuild.Changed()
	// The keep-alive's first refresh usually lands before this loop exists,
	// and a wake is only for a send after the channel was taken. Read what
	// it has already reported, after taking the channel so nothing falls
	// between the two. (A tokio watch receiver sees that earlier send as a
	// change by itself.)
	c.dashboard.SetDaemonBuild(c.daemonBuild.Borrow())
	criticalChanged := c.criticalOperationsChanged.Changed()
	// stashed are the feeds whose message a losing wait took and the feed
	// holds for the next drain.
	stashed := map[string]bool{}
	// Startup awaited the daemon and restored state before this point; the
	// first pass starts here, so only the first frame's own work is counted.
	c.loopStalls.forgetPass()
	// inputEnded is whether the loop ended because the terminal's input did.
	inputEnded := false
loop:
	for {
		c.loopStalls.phase(loopStallsPhaseHousekeeping)
		c.updateSubagentScope()
		c.reconcileStoredSessionSummaries()
		if c.shutdownRequestedAt == nil {
			c.refreshControllerDerivedState()
			c.startSessionsTextSearch()
			c.reconcileWikiSyncs()
		}
		// The startup update notice waits for the same settled surface as a
		// hint, so its display time starts once it can be drawn rather than
		// behind the splash, and it goes first so the hints wait for it.
		if updateNotice != nil && c.readyForAHint() {
			switch notice := updateNotice.(type) {
			case controller.StartupUpdateNoticeAvailable:
				c.dashboard.SetNotice(notice.Text)
			case controller.StartupUpdateNoticeFailed:
				c.dashboard.SetFailureNotice(notice.Text)
			}
			updateNotice = nil
			pacer.markUrgent()
		}
		// A hint that reaches the bar needs the frame that draws it,
		// whatever this wakeup was otherwise going to do: the next pass
		// records it as shown.
		if hints.pump(&c.notices, c.readyForAHint(), time.Now()) {
			pacer.markUrgent()
		}
		c.loopStalls.phase(loopStallsPhaseDraw)
		started := time.Now()
		if pacer.shouldDraw(started) {
			if err := c.draw(); err != nil {
				return nil, err
			}
			pacer.drew(started, time.Now())
		}
		c.loopStalls.phase(loopStallsPhaseNotifications)
		// After the frame, so a bell never precedes the row it is about.
		if !pacer.pending() {
			if err := c.emitNotifications(); err != nil {
				return nil, err
			}
		}
		c.loopStalls.phase(loopStallsPhaseHousekeeping)
		now := time.Now()
		feedGate := pacer.feedGate(now)
		deferredFrame := pacer.deferredFrame(now)
		input := false
		var action tui.DashboardAction = tui.DashboardActionNone{}
		var chatOutcome chat.ChatEventOutcome = chat.ChatEventOutcomeNone{}
		// The winning arm takes the message that woke the loop; the drains
		// below batch whatever is queued behind it. The order is the
		// priority: input first, so a key never waits behind a feed, then
		// the timers, which fire at most once per period and so cannot
		// starve the feeds after them. Feeds are held until a paced frame
		// could show what they bring.
		c.loopStalls.selectStarted()
		waitCtx, cancelWaits := context.WithCancel(ctx)
		arms := newLoopArms(waitCtx)
		// The warm chat's own feeds: remote command results, its clipboard
		// and history I/O, dictation, and the session view. They run
		// whether or not the chat is on screen, which is what keeps an
		// off-screen chat current.
		login, chats := c.login, c.chats
		// armFailure is a wait that failed for a reason other than being
		// cancelled; the pass reports it once every wait has ended.
		var armFailure error
		arms.start("conversation terminals", func(ctx context.Context) func() {
			var update loginTerminalUpdate
			var fromLogin bool
			var pumpErr error
			if _, err := paced(ctx, feedGate, func(ctx context.Context) struct{} {
				update, fromLogin, pumpErr = loginTerminalPump(ctx, login, chats)
				return struct{}{}
			}); err != nil {
				return nil
			}
			if pumpErr != nil {
				if ctx.Err() != nil {
					return nil
				}
				return func() { armFailure = l10n.Errorf("pump the conversation terminals: %w", pumpErr) }
			}
			return func() {
				pacer.mark()
				if fromLogin {
					c.acceptLoginUpdate(update)
				} else {
					// Only conversations visible in the frame advance
					// receipts.
					c.acknowledgeVisibleChats()
				}
			}
		})
		for _, persistence := range []struct {
			name    string
			running bool
			wait    func(context.Context)
		}{
			{"sidebar_size_persistence", c.sidebarSizePersistence.isRunning(), c.sidebarSizePersistence.wait},
			{"pane_size_persistence", c.paneSizePersistence.isRunning(), c.paneSizePersistence.wait},
			{"layout_persistence", c.layoutPersistence.isRunning(), c.layoutPersistence.wait},
		} {
			if !persistence.running {
				continue
			}
			arms.start(persistence.name, func(ctx context.Context) func() {
				persistence.wait(ctx)
				if ctx.Err() != nil {
					return nil
				}
				return pacer.mark
			})
		}
		startFeedArm(arms, "quota", feedGate, c.quota, stashed)
		startFeedArm(arms, "profile_capabilities", feedGate, c.profileCapabilities, stashed)
		startFeedArm(arms, "worker", feedGate, c.worker, stashed)
		startFeedArm(arms, "runtime_reviews", feedGate, c.runtimeReviews, stashed)
		startFeedArm(arms, "runtime_notices", feedGate, c.runtimeNotices, stashed)
		startFeedArm(arms, "runtime_decision_cards", feedGate, c.runtimeDecisionCards, stashed)
		startFeedArm(arms, "runtime_alerts", feedGate, c.runtimeAlerts, stashed)
		startFeedArm(arms, "runtime_ui_requests", feedGate, c.runtimeUIRequests, stashed)
		startFeedArm(arms, "runtime_config", feedGate, c.runtimeConfig, stashed)
		startFeedArm(arms, "runtime_health", feedGate, c.runtimeHealth, stashed)
		startFeedArm(arms, "runtime_state", feedGate, c.runtimeState, stashed)
		startFeedArm(arms, "import_profiles", feedGate, c.importProfiles, stashed)
		startFeedArm(arms, "import_tasks", feedGate, c.importTasks, stashed)
		startFeedArm(arms, "lifecycle", feedGate, c.lifecycle, stashed)
		startFeedArm(arms, "dashboard_io", feedGate, c.dashboardIo, stashed)

		var terminationDone <-chan struct{}
		if c.shutdownRequestedAt == nil {
			terminationDone = termination.Done()
		}
		var autoscrollC <-chan time.Time
		if _, _, ok := c.autoscrollRequest(); ok {
			autoscrollC = autoscrollTick.C
		}
		var deferredC <-chan time.Time
		var deferredTimer *time.Timer
		if deferredFrame != nil {
			deferredTimer = time.NewTimer(time.Until(*deferredFrame))
			deferredC = deferredTimer.C
		}
		var splashC <-chan time.Time
		if c.splash != nil {
			splashC = splashTick.C
		}
		var animationC <-chan time.Time
		if c.needsAnimation() {
			animationC = animationTicker.C
		}
		var autoAfkErrors <-chan string
		if c.autoAfk != nil {
			autoAfkErrors = c.autoAfk.errors
		}
		var criticalC <-chan struct{}
		if c.shutdownRequestedAt != nil {
			criticalC = criticalChanged
		}
		const (
			wokeNone = iota
			wokeCancelled
			wokeTermination
			wokeInput
			wokeAutoscroll
			wokeDeferredFrame
			wokeSplash
			wokeClock
			wokeAnimation
			wokeDaemonBuild
			wokePresence
			wokeAutoAfk
			wokeCritical
			wokeArm
		)
		var woke int
		var event terminalEvent
		var eventOK bool
		var autoAfkError string
		var autoAfkOK bool
		var winner loopArmResult
		// Rust's select! is biased: the first arm in source order that is
		// ready wins. Termination, then input, then the timers and watches,
		// then the feeds are tried in that order; only when none is ready
		// does the loop block on all of them at once. The feeds' waits are
		// functions, so they run as goroutines whose results arrive on
		// arms.results; every feed is drained after any wakeup, so their
		// order among themselves does not matter.
		for {
			woke = wokeNone
			select {
			case <-terminationDone:
				woke = wokeTermination
			default:
				select {
				case event, eventOK = <-c.events:
					woke = wokeInput
				default:
					select {
					case <-autoscrollC:
						woke = wokeAutoscroll
					case <-deferredC:
						woke = wokeDeferredFrame
					case <-splashC:
						woke = wokeSplash
					case <-clockTick.C:
						woke = wokeClock
					case <-animationC:
						woke = wokeAnimation
					case <-daemonBuildChanged:
						woke = wokeDaemonBuild
					case <-presenceChanged:
						woke = wokePresence
					case autoAfkError, autoAfkOK = <-autoAfkErrors:
						woke = wokeAutoAfk
					case <-criticalC:
						woke = wokeCritical
					default:
						select {
						case <-ctx.Done():
							woke = wokeCancelled
						case <-terminationDone:
							woke = wokeTermination
						case event, eventOK = <-c.events:
							woke = wokeInput
						case <-autoscrollC:
							woke = wokeAutoscroll
						case <-deferredC:
							woke = wokeDeferredFrame
						case <-splashC:
							woke = wokeSplash
						case <-clockTick.C:
							woke = wokeClock
						case <-animationC:
							woke = wokeAnimation
						case <-daemonBuildChanged:
							woke = wokeDaemonBuild
						case <-presenceChanged:
							woke = wokePresence
						case autoAfkError, autoAfkOK = <-autoAfkErrors:
							woke = wokeAutoAfk
						case <-criticalC:
							woke = wokeCritical
						case winner = <-arms.results:
							woke = wokeArm
						}
					}
				}
			}
			if woke == wokeAutoAfk && !autoAfkOK {
				// `Some(error) = errors.recv()`: a closed channel fails the
				// pattern, which disables the arm for this select.
				autoAfkErrors = nil
				continue
			}
			break
		}
		if deferredTimer != nil {
			deferredTimer.Stop()
		}
		cancelWaits()
		losers := arms.finish()
		// settleArms runs what the waits that lost had received and reports
		// a wait that failed.
		settleArms := func() error {
			applyLoopArms(losers)
			return armFailure
		}
		if woke == wokeCancelled || (woke == wokeArm && winner.apply == nil) {
			// The caller ended the run. A wait that ended without a message
			// did so only because its context was cancelled.
			applyLoopArms(losers)
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			return nil, errors.New("a dashboard wait ended without a message while its context was live") //l10n:ignore internal invariant that never reaches a person
		}
		switch woke {
		case wokeTermination:
			c.loopStalls.woke("termination")
			c.beginShutdown(false)
			pacer.markUrgent()
		case wokeInput:
			c.loopStalls.woke("input")
			input = true
			// Pure pointer motion earns an urgent frame only when it
			// changes the screen (a drag, a hover transition, an armed
			// control): deciding that needs the batch's outcome, below.
			// Every other input is drawn at once, as before.
			pureMotion := isPureMouseMotion(event.msg)
			if !pureMotion {
				pacer.markUrgent()
			}
			if !eventOK {
				if err := settleArms(); err != nil {
					return nil, err
				}
				inputEnded = true
				break loop
			}
			if event.err != nil {
				return nil, event.err
			}
			if isOperatorInput(event.msg) {
				c.autoAfk.input()
			}
			// A quit waits for work that may never finish, and raw mode turns
			// Ctrl-C into a key, so this is the way out. Every other key
			// stays ignored: a stray one must not abandon a save that is
			// about to finish.
			if c.shutdownRequestedAt != nil && isInterrupt(event.msg) {
				return nil, c.forceQuit(closeAndReport)
			}
			// Nothing behind the splash has been seen, so nothing there
			// should act on input yet.
			if c.shutdownRequestedAt != nil || c.splash != nil {
				if err := settleArms(); err != nil {
					return nil, err
				}
				continue loop
			}
			if c.login != nil {
				c.loginEvent(event.msg)
				if err := settleArms(); err != nil {
					return nil, err
				}
				continue loop
			}
			needsFrame, err := c.handleInputBatch(event.msg, &action, &chatOutcome)
			if err != nil {
				return nil, err
			}
			if pureMotion {
				_, actionNone := action.(tui.DashboardActionNone)
				_, outcomeNone := chatOutcome.(chat.ChatEventOutcomeNone)
				if needsFrame || !actionNone || !outcomeNone {
					pacer.markUrgent()
				} else {
					// Nothing changed and nothing was consumed: the
					// frame on screen is current, and queued feeds
					// need not wait behind a redraw that never comes.
					input = false
				}
			}
		case wokeAutoscroll:
			// A drag held past a scrollable surface's edge keeps scrolling
			// it and keeps extending the selection, the way a held pointer
			// does in a terminal's own selection.
			c.loopStalls.woke("autoscroll")
			input = true
			pacer.markUrgent()
			if err := c.applyAutoscroll(); err != nil {
				return nil, err
			}
		case wokeDeferredFrame:
			c.loopStalls.woke("deferred_frame")
		case wokeSplash:
			c.loopStalls.woke("splash")
			pacer.mark()
		case wokeClock:
			// Poll displayed time values without forcing a frame when none
			// of the visible clocks or countdowns changed.
			c.loopStalls.woke("clock")
			redraw := c.clockTickRedraws()
			presence := c.daemonPresence.Borrow()
			if notice := reconcileDaemonFailure(c.dashboard, presence); notice != 0 {
				c.daemonRunningAgain = notice
				redraw = true
			}
			redraw = c.notices.Expire(c.daemonRunningAgain, daemonRunningAgainDisplay) || redraw
			// The startup pick fires at most once, and opening the
			// conversation it chooses has to reach the screen.
			redraw = c.maybeOpenStartupSession() || redraw
			if redraw {
				pacer.mark()
			}
		case wokeAnimation:
			// Input redraws never advance animations. Only visible activity
			// arms this timer; settled conversations keep the slow clock.
			c.loopStalls.woke("animation")
			changed := c.dashboard.AnimationChanged()
			if !changed {
				if visible := c.visibleChat(); visible != nil {
					changed = visible.AnimationChanged()
				}
			}
			if changed {
				pacer.mark()
			}
		case wokeDaemonBuild:
			// Which daemon is in use: the keep-alive reports the build of
			// the daemon it attached to, and the Workspaces pane shows it.
			c.loopStalls.woke("daemon_build")
			daemonBuildChanged = c.daemonBuild.Changed()
			if c.dashboard.SetDaemonBuild(c.daemonBuild.Borrow()) {
				pacer.mark()
			}
		case wokePresence:
			c.loopStalls.woke("daemon_presence")
			var restart *UpgradeTarget
			presenceChanged, restart = c.followDaemonPresence(presenceReader)
			if restart != nil {
				restartExecutable = restart
			}
			pacer.mark()
		case wokeAutoAfk:
			c.loopStalls.woke("auto_afk")
			c.dashboard.SetFailureNotice(autoAfkError)
			pacer.mark()
		case wokeCritical:
			c.loopStalls.woke("critical_operations")
			criticalChanged = c.criticalOperationsChanged.Changed()
			pacer.markUrgent()
		case wokeArm:
			c.loopStalls.woke(winner.name)
			winner.apply()
		}
		if err := settleArms(); err != nil {
			return nil, err
		}
		c.loopStalls.phase(loopStallsPhaseDrainFeeds)
		if dispatchDashboardFeeds(input, c.cancelStalePathInput, func() bool {
			drained := c.drainFeeds()
			clear(stashed)
			return drained
		}) {
			// A background message can be queued behind a timer that won
			// the select, and the drain applies it here. Its result has to
			// reach the screen even when the timer itself had nothing to
			// show.
			pacer.mark()
		}
		c.loopStalls.phase(loopStallsPhasePersistence)
		if workspaceID, ok := c.dashboard.ActiveWorkspaceID(); ok {
			if _, known := c.knownWorkspaceLayouts[workspaceID]; known && c.dashboard.WorkspacePaneSizesModified(workspaceID) {
				c.paneSizePersistence.update(workspaceID, c.dashboard.PaneSizes())
			}
		}
		c.sidebarSizePersistence.update("global", c.dashboard.PaneSize(tui.SupportPaneSessions))
		c.saveActiveWorkspaceLayout()
		c.loopStalls.phase(loopStallsPhaseActions)
		if c.shutdownRequestedAt == nil {
			if err := c.runActions(ctx, chatOutcome, action); err != nil {
				return nil, err
			}
			c.loopStalls.phase(loopStallsPhaseHousekeeping)
			// The Sessions pane is a list of conversations, not a list of
			// things to go and open, so the transcript follows its selection.
			c.reconcileConversationAttachments()
			c.refreshGoContext()
			c.refreshGitStatus()
			c.usageReport.sync(c.dashboard, c.dashboardIoTx)
		}
		if build := c.dashboard.TakeResumeRowsBuild(); build != nil {
			generation := tui.ResumeRowsBuildGeneration(build)
			spawnIO("session search", c.dashboardIoTx,
				func() (tui.ResumeRowsAnswer, error) { return build.Build(), nil },
				func(answer tui.ResumeRowsAnswer, err error) dashboardIoUpdate {
					return dashboardIoUpdateResumeRows{generation: generation, answer: answer, err: err}
				})
		}
		if c.wikiSearchTask != nil {
			if id, ok := c.dashboard.ResumeSearchRequestID(); !ok || id != c.wikiSearchTask.generation {
				c.wikiSearchTask.cancel()
				c.wikiSearchTask = nil
			}
		}
		c.captureComposerDrafts()
		c.rememberGoSelection()
		if c.shutdownRequestedAt != nil && c.refreshShutdownNotice() {
			break
		}
	}
	exit, err = c.finishDashboard(restartExecutable, closeAndReport)
	if err == nil && inputEnded && restartExecutable == nil {
		// Input ends only when the terminal is gone. The hangup that says so
		// too may not have been handled yet, so this exit fails by itself.
		// That includes a quit still waiting for its saves, which this cut
		// short; a quit that has finished leaves the loop by its own way out.
		// A restart goes on to the upgraded executable.
		return nil, l10n.Errorf("the terminal closed while the dashboard was open")
	}
	return exit, err
}

// openDaemonPresence is the loop's one reader of the keep-alive's presence
// and the channel that wakes the loop for it. The keep-alive's first refresh
// usually lands before the loop exists, and a channel taken after a send is
// not woken by it. So the reader looks at what was already reported after
// the channel is taken, and a report other than the Attached the keep-alive
// starts with is left unseen behind a channel that is already closed: the
// first pass takes it through the same wake as any later change, so a newer
// daemon ends that pass like a restart reported a moment later would.
func (c *dashboardContext) openDaemonPresence() (*async.WatchCellReader[DaemonPresence], <-chan struct{}) {
	reader := c.daemonPresence.Reader()
	changed := c.daemonPresence.Changed()
	if _, attached := reader.BorrowAndUpdate().(DaemonPresenceAttached); attached {
		return reader, changed
	}
	reader.MarkChanged()
	reported := make(chan struct{})
	close(reported)
	return reader, reported
}

// followDaemonPresence answers a wake of the presence channel with the
// channel for the next change and the build to restart into when a newer
// daemon owns the instance. It acts only on a presence reader has not seen,
// so a send that falls between taking a channel and the read that sees it is
// not acted on twice.
func (c *dashboardContext) followDaemonPresence(reader *async.WatchCellReader[DaemonPresence]) (<-chan struct{}, *UpgradeTarget) {
	changed := c.daemonPresence.Changed()
	if unseen, _ := reader.HasChanged(); !unseen {
		return changed, nil
	}
	// The keep-alive no longer starts a daemon, so a daemon that is gone has
	// to be visible instead of silently replaced.
	switch presence := reader.BorrowAndUpdate().(type) {
	case DaemonPresenceUpgraded:
		if c.shutdownRequestedAt == nil {
			target := presence.Target
			c.requestShutdown()
			return changed, &target
		}
	case DaemonPresenceAttached:
		c.dashboard.InvalidateDraftCapabilities()
		c.daemonRunningAgain = showDaemonReattached(c.dashboard)
	case DaemonPresenceMissing:
		// The reason is already in the log. The notice bar is one line, so
		// it carries the action instead.
		slog.Warn("the Mjolnir daemon is not running", "reason", presence.Reason)
		c.dashboard.SetFailureNotice(l10n.T(daemonUnavailableNotice))
	}
	return changed, nil
}

// dispatchDashboardFeeds leaves queued feeds for the pass after an input
// frame: the frame that shows the input is drawn before any queued feed
// message is applied, and the next wakeup drains them. Only the bookkeeping
// the input itself can invalidate runs now. It reports whether a drain
// applied anything.
func dispatchDashboardFeeds(input bool, cancelStalePathInput func(), drain func() bool) bool {
	if input {
		cancelStalePathInput()
		return false
	}
	return drain()
}

// applyLoopArms runs what the waits that lost the select had received.
func applyLoopArms(results []loopArmResult) {
	for _, result := range results {
		result.apply()
	}
}

// goStartupRecord asks the daemon which session a fast start opens on. A
// stopped one is read again with its verdict, which the dashboard keeps.
func goStartupRecord(ctx context.Context, dashboard *tui.DashboardState, workspaceID string, lastSessionID *string) (*core.SessionRecord, error) {
	daemonClient, err := ConnectOrStart(ctx)
	if err != nil {
		return nil, err
	}
	defer daemonClient.Close()
	api, err := daemonClient.HTTP(ctx)
	if err != nil {
		return nil, err
	}
	startup, err := api.GoStartupSession(ctx, workspaceID, lastSessionID)
	if err != nil {
		return nil, err
	}
	if startup == nil || startup.State != core.SessionStateStopped {
		return startup, nil
	}
	current, err := api.SessionRecordWithVerdict(ctx, startup.ID)
	if err != nil {
		return nil, err
	}
	if current == nil {
		return nil, nil
	}
	record := current.Record
	dashboard.RememberStoppedRecord(*current)
	return &record, nil
}

// isPureMouseMotion is pointer motion holding no button: not a drag, so
// an unconsumed one changes no hover, drag, selection or armed-control
// state worth an urgent frame.
func isPureMouseMotion(event tea.Msg) bool {
	motion, ok := event.(tea.MouseMotionMsg)
	return ok && motion.Button == tea.MouseNone
}

// handleInputBatch dispatches one input event and the ones already queued
// behind it. It reports whether any event in the batch was consumed or was
// not a pure pointer motion, which is how the caller tells a motion that
// changed the screen from one that did not.
//
// Key repeats and pastes arrive as several ready events, and they coalesce
// into one frame; the first event that asks for work ends the batch so that
// dispatch still follows input order. Within the batch, only an event that
// is resolved against the frame needs that frame rebuilt first: a pointer is
// hit-tested against the controls the last frame registered, and a modal
// opened by the previous key registers its controls on the frame after it
// opens. An event that changed nothing leaves the frame current, so it
// needs no rebuild.
func (c *dashboardContext) handleInputBatch(event tea.Msg, action *tui.DashboardAction, chatOutcome *chat.ChatEventOutcome) (bool, error) {
	// The user acting is the strongest signal there is about which
	// conversation they want, so it takes the choice away from the startup
	// pick before that pick can override their input.
	switch event.(type) {
	case tea.KeyPressMsg, tea.KeyReleaseMsg, tea.MouseMsg, tea.PasteMsg:
		c.cancelStartupSession()
	}
	previousConsumed := false
	needsFrame := false
	for {
		_, isMouse := event.(tea.MouseMsg)
		if (previousConsumed && (isMouse || c.dashboard.ModalOpen())) || c.dashboard.NotificationInputNeedsFrame() {
			c.loopStalls.phase(loopStallsPhaseDraw)
			if err := c.draw(); err != nil {
				return false, err
			}
			c.loopStalls.phase(loopStallsPhaseArm)
		}
		if openingCancelEvent(event, c.focusedPaneIsOpening(), c.dashboard.ModalOpen() || c.dashboard.OnlyTooSmallShown(), c.dashboard.NotificationFormOwnsKeyboard()) {
			c.cancelChatOpen()
			c.dashboard.FocusSessions()
			c.dashboard.SetNotice(l10n.T("Session opening cancelled. Press Enter in Sessions to retry."))
			return true, nil
		}
		// The prefix router runs here and nowhere else: this loop forwards
		// the literal doubled prefix into the panes and the composer, and a
		// second pass down there would arm the prefix again on that very
		// key.
		route := c.dashboard.RouteBoundKeyEvent(event)
		if command, ok := route.(tui.KeyRouteCommand); ok && !c.dashboard.CommandAllowedNow(command.ID) {
			route = tui.KeyRouteConsumed{}
		}
		var consumed, batched bool
		switch routed := route.(type) {
		case tui.KeyRouteCommand:
			c.dashboard.CancelAllComponentPointers(c.chats)
			// Detaching from an open conversation has to save the draft and
			// the read cursor, which is the chat's own bookkeeping rather
			// than the dashboard's.
			visible := c.visibleChat()
			switch {
			case routed.ID == tui.CommandIdQuitDetach && visible != nil:
				*chatOutcome = visible.Detach()
			case routed.ID == tui.CommandIdSwitchWorkspace:
				*action = tui.DashboardActionNone{}
				if routed.Index != nil {
					*action = c.dashboard.SelectWorkspaceIndex(*routed.Index)
				}
			default:
				*action = c.dashboard.DispatchCommand(routed.ID)
			}
			consumed, batched = true, false
		case tui.KeyRouteConsumed:
			consumed, batched = true, false
		default:
			// Selection sees mouse and Esc first: a drag inside a pane
			// belongs to the engine, and everything else comes back out for
			// the view.
			switch selection := c.routeSelection(event).(type) {
			case selectionRoutingConsumed:
				consumed, batched = true, true
			case selectionRoutingCopy:
				if err := c.copySelection(selection.surface, selection.selectionRange); err != nil {
					return false, err
				}
				consumed, batched = true, true
			case selectionRoutingForward:
				consumed, batched = dispatchEvent(c, selection.event, action, chatOutcome)
			}
		}
		previousConsumed = consumed
		if consumed || !isPureMouseMotion(event) {
			needsFrame = true
		}
		if !batched {
			return needsFrame, nil
		}
		// A zero timeout: only events already queued join the batch.
		select {
		case next, ok := <-c.events:
			if !ok {
				return needsFrame, nil
			}
			if next.err != nil {
				return false, next.err
			}
			event = next.msg
			if isOperatorInput(event) {
				c.autoAfk.input()
			}
		default:
			return needsFrame, nil
		}
	}
}

// runActions carries out what this pass's input and background results
// asked for, in the order Rust runs them.
func (c *dashboardContext) runActions(ctx context.Context, chatOutcome chat.ChatEventOutcome, action tui.DashboardAction) error {
	c.applyChatOutcome(chatOutcome)
	if err := applyDashboardAction(ctx, c, action); err != nil {
		return err
	}
	// A settled Git identity check lets the new session it held back
	// continue as though the user had just asked for it.
	if followup := c.dashboard.TakeGitIdentityFollowup(); followup != nil {
		if err := applyDashboardAction(ctx, c, followup); err != nil {
			return err
		}
	}
	// A session wizard that left for Settings through its own Add machine…
	// opens again once Settings has closed. It is the person's own flow, so
	// it goes before anything an agent asked for.
	if reopen, ok := c.dashboard.TakeWizardReturn(); ok {
		if err := applyDashboardAction(ctx, c, reopen); err != nil {
			return err
		}
	}
	// Requests an agent made for the person run as their keys would, after
	// the person's own input; one held behind a dialog runs once the dialog
	// has closed.
	requested := c.uiRequestActions
	c.uiRequestActions = nil
	for _, request := range requested {
		if err := applyDashboardAction(ctx, c, request); err != nil {
			return err
		}
	}
	for {
		followup := c.dashboard.TakeUIFollowup()
		if followup == nil {
			break
		}
		if err := applyDashboardAction(ctx, c, followup); err != nil {
			return err
		}
	}
	// Input or a background result can open an isolated creation review;
	// either way its prerequisite check starts here.
	if discovery := c.dashboard.TakeProjectDiscovery(); discovery != nil {
		if err := applyDashboardAction(ctx, c, discovery); err != nil {
			return err
		}
	}
	if check, ok := c.dashboard.TakePrerequisiteCheck(); ok {
		if err := applyDashboardAction(ctx, c, check); err != nil {
			return err
		}
	}
	// A wizard that just opened reads the stored project and mount history
	// again: this run's sessions may have added to it.
	if refresh, ok := c.dashboard.TakeMountHistoryRefresh(); ok {
		if err := applyDashboardAction(ctx, c, refresh); err != nil {
			return err
		}
	}
	// What is there is checked at startup and whenever a picker opens, one
	// check at a time.
	if check := c.dashboard.TakeAvailabilityCheck(); check != nil {
		if err := applyDashboardAction(ctx, c, check); err != nil {
			return err
		}
	}
	// Settings shows whether each saved profile has a daemon login. Request
	// status off the loop; this is the one place that starts it so every
	// surface that opens Settings is covered.
	if generation, ok := c.dashboard.TakeProfileLoginRefresh(); ok {
		spawnProfileLoginStatuses(generation, c.dashboardIoTx)
	}
	if generation, profileID, ok := c.dashboard.TakeSetupLogin(); ok {
		if err := applyDashboardAction(ctx, c, tui.DashboardActionSetupLogin{Generation: generation, ProfileID: profileID}); err != nil {
			return err
		}
	}
	return nil
}

// terminalHandback restores the terminal before reporting failures. Normal
// and forced quits call it explicitly. On an early error only the defer runs.
func (c *dashboardContext) terminalHandback() func() {
	return sync.OnceFunc(func() {
		c.terminal.close()
		c.printSaveFailures()
	})
}

// forceQuit ends a quit that is still waiting. It hands the terminal back
// and says what was abandoned. It waits for none of the dashboard's
// background work, and the forcedExit it returns keeps the callers from
// waiting for it either.
func (c *dashboardContext) forceQuit(closeAndReport func()) error {
	// Between two saves of one draft nothing is in flight, so the quit can be
	// waiting while no operation is there to name.
	message := l10n.T("Exited before the quit had finished. Changes may not have been saved.")
	blockers := c.criticalOperations.Blockers()
	if len(blockers) > 0 {
		message = l10n.F("Exited without waiting for: %s. Changes may not have been saved.", strings.Join(blockers, ", "))
	}
	c.cancelBackgroundWork()
	closeAndReport()
	slog.Warn("the dashboard was told to exit without waiting for its operations", "operations", blockers)
	return &forcedExit{message: message}
}

// printSaveFailures reports the saves that failed on stderr, once the
// terminal has been handed back.
func (c *dashboardContext) printSaveFailures() {
	for _, destination := range c.mbxInstalls {
		if failure := destination.exitReport(); failure != "" {
			fmt.Fprintln(os.Stderr, core.VisibleReport(failure))
		}
	}
	for _, id := range sortedKeys(c.draftSaveFailures) {
		fmt.Fprintln(os.Stderr, core.VisibleReport(c.draftSaveFailures[id]))
	}
	for _, id := range sortedKeys(c.readReceipts.failures) {
		fmt.Fprintln(os.Stderr, core.VisibleReport(l10n.F("Could not save read status for %s: %s", c.sessionNoticeName(id), c.readReceipts.failures[id])))
	}
}

// finishDashboard tears the run down once the loop has ended: it hands the
// terminal back, saves what is left within one budget, shuts the session
// manager down, and says how the run ended.
func (c *dashboardContext) finishDashboard(restartExecutable *UpgradeTarget, closeAndReport func()) (dashboardExit, error) {
	loopEndedAt := time.Now()
	// Capture the feed-owned projection at the exit decision, before cleanup
	// can close feeds or change the dashboard's state.
	var detached detachedSessions = detachedSessionsUnknown{}
	switch c.daemonPresence.Borrow().(type) {
	case DaemonPresenceMissing:
		detached = detachedSessionsDaemonNotRunning{}
	case DaemonPresenceAttached:
		if c.runtimeState.IsOpen() && !c.runtimeState.SourceIsClosed() &&
			!c.runtimeHealth.SourceIsClosed() && c.runtimeHealth.Latest().RefreshError == nil {
			projection := c.runtimeState.Latest()
			roots := sessionRootsFromProjection(&projection.Records, &projection.Subagents)
			count := 0
			for _, session := range roots {
				if session.lifecycle.IsDashboardVisible() {
					count++
				}
			}
			detached = detachedSessionsKnown{count: count}
		}
	default:
	}
	autoAfkStartedAt := time.Now()
	c.autoAfk.shutdown()
	autoAfkFinishedAt := time.Now()
	c.cancelBackgroundWork()
	quitDetached := c.quitDetached
	// Hand the terminal back before saying anything on it; the warm chat
	// and the background feeds are torn down after.
	var resume *upgradeResume
	if restartExecutable != nil {
		captured := c.captureUpgrade()
		resume = &captured
	}
	closeAndReport()
	for _, sessionID := range sortedKeys(c.chats) {
		c.dropChat(sessionID)
	}
	// All final persistence shares one budget; independent saves run
	// together.
	deadline := time.Now().Add(saveAckTimeout)
	workspaceID, hasWorkspace := c.dashboard.ActiveWorkspaceID()
	lastWorkspace := func(ctx context.Context) error {
		if !hasWorkspace {
			return nil
		}
		daemonClient, err := client.ConnectExisting(ctx)
		if err != nil {
			return err
		}
		defer daemonClient.Close()
		api, err := daemonClient.HTTP(ctx)
		if err != nil {
			return err
		}
		return api.TouchWorkspace(ctx, workspaceID)
	}
	saves := func() [4]*shutdownSaveFailure {
		var results [4]*shutdownSaveFailure
		var group sync.WaitGroup
		for index, save := range []func() *shutdownSaveFailure{
			func() *shutdownSaveFailure {
				return finishShutdownSave(l10n.T("sidebar size"), deadline, func(context.Context) error { return c.sidebarSizePersistence.finish() })
			},
			func() *shutdownSaveFailure {
				return finishShutdownSave(l10n.T("workspace pane sizes"), deadline, func(context.Context) error { return c.paneSizePersistence.finish() })
			},
			func() *shutdownSaveFailure {
				return finishShutdownSave(l10n.T("workspace layout"), deadline, func(context.Context) error { return c.layoutPersistence.finish() })
			},
			func() *shutdownSaveFailure {
				return finishShutdownSave(l10n.T("last workspace"), deadline, lastWorkspace)
			},
		} {
			group.Add(1)
			go func() {
				defer group.Done()
				results[index] = save()
			}()
		}
		group.Wait()
		return results
	}
	manager := func() error {
		shutdown := c.workerShutdown
		c.workerShutdown = nil
		if shutdown == nil {
			return nil
		}
		if err := shutdown.Shutdown(context.Background()); err != nil {
			return l10n.Errorf("shut down dashboard session manager: %w", err)
		}
		return nil
	}
	savesDone, managerDone := overlapFinalCleanup(saves, manager)
	for _, failure := range savesDone.output {
		if failure != nil {
			failure.tell(os.Stderr)
		}
	}
	isRestart := restartExecutable != nil && resume != nil
	var exit dashboardExit
	switch {
	case isRestart:
		exit = dashboardExitRestart{target: *restartExecutable, resume: resume}
	case quitDetached:
		exit = dashboardExitDetached{sessions: detached}
	case c.shutdownRequestedAt != nil:
		exit = dashboardExitInterrupted{}
	default:
		exit = dashboardExitNormal{}
	}
	dashboardDropStartedAt := time.Now()
	lastQuitTimings.mu.Lock()
	lastQuitTimings.timings = &quitTimings{
		requestedAt:              c.shutdownRequestedAt,
		loopEndedAt:              loopEndedAt,
		autoAfkStartedAt:         autoAfkStartedAt,
		autoAfkFinishedAt:        autoAfkFinishedAt,
		savesStartedAt:           savesDone.startedAt,
		savesFinishedAt:          savesDone.finishedAt,
		sessionManagerStartedAt:  managerDone.startedAt,
		sessionManagerFinishedAt: managerDone.finishedAt,
		dashboardDropStartedAt:   dashboardDropStartedAt,
		dashboardDropFinishedAt:  dashboardDropStartedAt,
		returnedAt:               dashboardDropStartedAt,
	}
	lastQuitTimings.mu.Unlock()
	if err := managerDone.output; err != nil {
		if !isRestart {
			return nil, err
		}
		slog.Warn("old terminal session manager failed during upgrade handoff", "error", err)
	}
	return exit, nil
}

// openDashboardContext takes the terminal and starts every background feed
// over the state loaded before it (DashboardContext::open).
func openDashboardContext(loaded loadedDashboard, terminal *terminalGuard, events terminalEvents, daemonPresence *async.WatchCell[DaemonPresence], daemonBuild *async.WatchCell[string], hooks DaemonHooks) (*dashboardContext, error) {
	bootstrapMetadata := loaded.bootstrap.Projection.Metadata
	knownWorkspaces := workspaceExistence(bootstrapMetadata.WorkspaceNames, bootstrapMetadata.DefaultWorkspaceExists)
	if _, exists := knownWorkspaces[loaded.workspaceID]; !exists {
		return nil, l10n.Errorf("The workspace no longer exists.")
	}
	ctrl := loaded.controller
	for _, session := range ctrl.State.Sessions.All() {
		knownWorkspaces[session.WorkspaceID] = struct{}{}
	}
	bootstrap := loaded.bootstrap
	dashboard := tui.NewDashboardState(ctrl.Config, ctrl.State, map[string]wiretypes.ProfileQuota{})
	dashboard.SetWorkspaceNames(bootstrapMetadata.WorkspaceNames)
	dashboard.SetLaunchRecency(loaded.launchRecency)
	dashboard.SetSessionAttention(bootstrap.Projection.Metadata.SessionAttention)
	dashboard.SetPriority(bootstrap.Projection.PriorityNotifications, bootstrap.Projection.PriorityActivity)
	dashboard.SetNotificationCards(bootstrap.Projection.Metadata.NotificationCards)
	dashboard.SetFormHolders(bootstrap.Projection.Metadata.FormHolders)
	dashboard.SetUnreadFrontiers(bootstrap.Projection.Metadata.UnreadFrontiers)
	dashboard.SetNotificationDismissals(bootstrap.Projection.Metadata.NotificationDismissals)
	// Sessions inherit this host's Git author identity; the first new
	// session of the run makes sure there is one.
	dashboard.RequireGitIdentityCheck()
	for _, id := range sortedKeys(loaded.layouts) {
		dashboard.CacheWorkspacePaneSizes(id, loaded.layouts[id])
	}
	for _, id := range sortedKeys(loaded.conversationLayouts) {
		dashboard.CacheWorkspaceLayout(id, cloneConversationLayout(loaded.conversationLayouts[id]))
	}
	workspaceID := loaded.workspaceID
	dashboard.SetActiveWorkspace(&workspaceID)
	notices := chat.NewNotices()
	dashboard.ShareNotices(notices)
	routeNoticesToDashboard(notices)
	for _, sessionID := range sortedKeys(loaded.queuedPrompts) {
		dashboard.ApplyQueuedPrompts(sessionID, loaded.queuedPrompts[sessionID])
	}

	remoteWorker, err := hooks.SpawnRemoteDashboardWorkerPoller(workspaceID, bootstrap)
	if err != nil {
		return nil, err
	}
	// Each source comes before the read of its opening value, and the read
	// goes through it and marks that value seen, so a value published at any
	// later moment is delivered by the feed and none is applied twice.
	runtimeStateSource := daemonfeed.NewWatchSource(remoteWorker.State)
	healthSource := daemonfeed.NewWatchSource(remoteWorker.Health)
	reviewSource := daemonfeed.NewWatchSource(remoteWorker.Reviews)
	noticeSource := daemonfeed.NewWatchSource(remoteWorker.Notices)
	decisionCardSource := daemonfeed.NewWatchSource(remoteWorker.DecisionCards)
	uiRequestSource := daemonfeed.NewWatchSource(remoteWorker.UIRequests)
	quotaSource := daemonfeed.NewWatchSource(remoteWorker.Quotas)
	profileCapabilitySource := daemonfeed.NewWatchSource(remoteWorker.ProfileCapabilities)
	configSource := daemonfeed.NewWatchSource(remoteWorker.Config)
	initialState := runtimeStateSource.BorrowAndUpdate()
	// Apply bootstrap lifecycle and resource views even when the first
	// delta contains no changes and therefore causes no watch wakeup.
	runtimeStateSource.MarkChanged()
	dashboard.SetSessionVerdicts(initialState.Verdicts)
	dashboard.SetMoveSnapshot(initialState.Moves)
	dashboard.SetRecentLaunch(initialState.RecentLaunch)
	dashboard.SetContainerCapacities(initialState.ContainerCapacities)
	dashboard.SetFeedFailure(healthSource.BorrowAndUpdate().Error())
	runtimeReviewViews := map[string][]wiretypes.RuntimeReviewView{}
	var reviews []wiretypes.RuntimeReviewView
	for _, review := range reviewSource.BorrowAndUpdate() {
		runtimeReviewViews[review.SessionID] = append(runtimeReviewViews[review.SessionID], review)
	}
	for _, sessionID := range sortedKeys(runtimeReviewViews) {
		reviews = append(reviews, runtimeReviewViews[sessionID]...)
	}
	dashboard.SetSessionReviews(reviews)
	dashboard.SetDecisionCards(decisionCardSource.BorrowAndUpdate())
	// Notices already queued when this surface attaches belong to whatever
	// was on screen before it, so start after them rather than replaying
	// them into the notice bar.
	attachedNotices := noticeSource.BorrowAndUpdate()
	dashboard.SetStagingWarning(attachedNotices.StagingWarning)
	reportedNotices := wiretypes.RuntimeNoticeCursorAfter(attachedNotices.Incarnation, attachedNotices.Notices)
	showStartupDiagnostics(dashboard, &reportedNotices, attachedNotices)
	// Like notices, requests already published when this surface attaches
	// were meant for whatever was on screen before it.
	uiRequestCursor := wiretypes.UiRequestCursorAfter(uiRequestSource.BorrowAndUpdate())
	dashboard.SetProfileCapabilities(profileCapabilitySource.BorrowAndUpdate())
	dashboard.SetQuotaSnapshot(quotaSource.BorrowAndUpdate().Snapshot)
	runtimeLaunch := configSource.BorrowAndUpdate()
	dashboard.SetRuntimeConfigWithKeys(runtimeLaunch.Config, runtimeLaunch.Availability, runtimeLaunch.ProfileCapabilityKeys)
	lifecycleUpdates := async.NewUnbounded[dashboardLifecycleUpdate]()
	criticalOperations, criticalOperationsChanged := client.NewCriticalOperationTracker()
	importUpdates := make(chan importProfileUpdate, 32)
	importTasks := make(chan dashboardImportUpdate, 8)
	dashboardIo := async.NewUnbounded[dashboardIoUpdate]()
	knownWorkspaceLayouts := make(map[string]struct{}, len(loaded.layouts))
	for id := range loaded.layouts {
		knownWorkspaceLayouts[id] = struct{}{}
	}
	workspaceLayouts := loaded.conversationLayouts
	if workspaceLayouts == nil {
		workspaceLayouts = map[string]core.ConversationLayout{}
	}
	sidebarSizePersistence := startSidebarSizePersistence(ctrl.Config.SidebarSize, notices)
	paneSizePersistence := startPaneSizesPersistence(loaded.layouts, notices)
	// The layouts persistence takes its own copy (Rust passes a clone), so
	// it and workspaceLayouts never share a map.
	layoutsForPersistence := make(map[string]core.ConversationLayout, len(loaded.conversationLayouts))
	for id, layout := range loaded.conversationLayouts {
		layoutsForPersistence[id] = cloneConversationLayout(layout)
	}
	layoutPersistence := startLayoutsPersistence(layoutsForPersistence, notices)
	autoAfkEnabled := ctrl.Config.Advanced.AutoAfkMinutes > 0
	autoAfkAway := ctrl.State.OperatorPresence.Away

	c := &dashboardContext{
		readClipboard:                   chat.ReadText,
		terminal:                        terminal,
		controller:                      ctrl,
		noticeNames:                     chat.NewSessionNames(&ctrl.State),
		storeRevision:                   loaded.storeRevision,
		workspaceID:                     workspaceID,
		clientID:                        loaded.clientID,
		dashboard:                       dashboard,
		paneSizePersistence:             paneSizePersistence,
		sidebarSizePersistence:          sidebarSizePersistence,
		layoutPersistence:               layoutPersistence,
		knownWorkspaceLayouts:           knownWorkspaceLayouts,
		knownWorkspaces:                 knownWorkspaces,
		workspaceLayouts:                workspaceLayouts,
		notices:                         notices,
		events:                          events,
		chats:                           map[string]*chat.ActiveChat{},
		departedRecords:                 map[string]core.SessionRecord{},
		questionDrafts:                  map[string][]cachedQuestionDraft{},
		transcriptPositions:             map[string]chat.TranscriptPosition{},
		questionTargetsSeen:             map[string]map[string]struct{}{},
		composerDaemonRequests:          map[string]chat.ChatDaemonSender{},
		draftSaveFailures:               map[string]string{},
		pendingDraftRecoveries:          map[string][]pendingDraftRecovery{},
		openingChatSessions:             map[tui.PaneId]string{},
		attachments:                     map[string]*sessionAttachment{},
		startup:                         idleStartupSession(),
		gitProbesInFlight:               map[string]struct{}{},
		controllerChanged:               true,
		criticalOperations:              criticalOperations,
		criticalOperationsChanged:       criticalOperationsChanged,
		loopStalls:                      newLoopStallsMeter(),
		daemonPresence:                  daemonPresence,
		daemonBuild:                     daemonBuild,
		autoAfk:                         newAutoAfkReporter(autoAfkEnabled, autoAfkAway),
		quota:                           daemonfeed.NewFeed[daemonfeed.QuotaPublication](quotaSource),
		worker:                          daemonfeed.NewFeed[sessionruntime.SessionManagerUpdate](daemonfeed.NewSessionManagerSource(remoteWorker.Updates)),
		runtimeState:                    daemonfeed.NewFeed[daemonfeed.RuntimeStateUpdate](runtimeStateSource),
		runtimeAlerts:                   daemonfeed.NewFeed[daemonfeed.AlertBatch](daemonfeed.NewUnboundedSource(remoteWorker.Alerts)),
		runtimeSubagentParents:          remoteWorker.SubagentParents,
		runtimeHealth:                   daemonfeed.NewFeed[daemonfeed.RuntimeFeedHealth](healthSource),
		runtimeReviews:                  daemonfeed.NewFeed[[]wiretypes.RuntimeReviewView](reviewSource),
		runtimeNotices:                  daemonfeed.NewFeed[daemonfeed.NoticePublication](noticeSource),
		reportedNotices:                 reportedNotices,
		runtimeDecisionCards:            daemonfeed.NewFeed[[]core.DecisionCard](decisionCardSource),
		runtimeUIRequests:               daemonfeed.NewFeed[[]wiretypes.UiRequest](uiRequestSource),
		uiRequestCursor:                 uiRequestCursor,
		runtimeReviewViews:              runtimeReviewViews,
		runtimeConfig:                   daemonfeed.NewFeed[daemonfeed.RuntimeLaunchConfig](configSource),
		profileCapabilities:             daemonfeed.NewFeed[core.ProfileCapabilitiesSnapshot](profileCapabilitySource),
		remoteLifecycleOperations:       map[string]remoteLifecycleObservation{},
		workerCommandsTx:                remoteWorker.Control,
		workerShutdown:                  remoteWorker.Shutdown,
		lifecycleUpdatesTx:              lifecycleUpdates,
		lifecycle:                       daemonfeed.NewFeed[dashboardLifecycleUpdate](daemonfeed.NewUnboundedSource(lifecycleUpdates)),
		lifecycleOperations:             map[string]*activeLifecycleOperation{},
		importUpdatesTx:                 importUpdates,
		importProfiles:                  daemonfeed.NewFeed[importProfileUpdate](daemonfeed.NewChannelSource[importProfileUpdate](importUpdates)),
		importTaskTx:                    importTasks,
		importTasks:                     daemonfeed.NewFeed[dashboardImportUpdate](daemonfeed.NewChannelSource[dashboardImportUpdate](importTasks)),
		nativeScanCache:                 mjimport.NewNativeScanCache(),
		selection:                       chat.NewSelectionState(),
		dashboardIoTx:                   dashboardIo,
		dashboardIo:                     daemonfeed.NewFeed[dashboardIoUpdate](daemonfeed.NewUnboundedSource(dashboardIo)),
		summaryReads:                    newSummaryReads(),
		materializedProjectionPermits:   make(chan struct{}, 2),
		materializedProjectionsInFlight: map[string]struct{}{},
		pendingMaterializedProjections:  map[string]queuedMaterializedProjection{},
		projectSourcesInFlight:          map[string]struct{}{},
		readReceipts:                    readReceipts{sessions: map[string]*receipt{}, failures: map[string]string{}},
		checkpointArchiveTargetsSeen:    map[string]string{},
		checkpointArchivePending:        map[string]uint64{},
	}
	c.resolveProjectSources()
	c.hydrateStoredSessionSummaries()
	return c, nil
}
