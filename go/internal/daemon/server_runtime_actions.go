// Port of mj-daemon/src/server_runtime/actions.rs.

package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/BrokkAi/acp-go/schema"
	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/controller"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/server"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

func requestPhoneActionCancellation(sessionID string, actionSessions map[uint64]string, actionCancellations map[uint64]phoneActionControl) bool {
	// Rust's maps are ordered by action id, and the first action that holds
	// the session and has a control takes the cancel.
	actionIDs := make([]uint64, 0, len(actionSessions))
	for actionID := range actionSessions {
		actionIDs = append(actionIDs, actionID)
	}
	slices.Sort(actionIDs)
	for _, actionID := range actionIDs {
		if actionSessions[actionID] != sessionID {
			continue
		}
		control, found := actionCancellations[actionID]
		if !found {
			continue
		}
		return control.requestCancel("person cancel from phone action")
	}
	return false
}

func trackStartedPhoneSession(activeActions map[string]struct{}, actionSessions map[uint64]string, actionID uint64, sessionID string) error {
	if _, active := activeActions[sessionID]; active {
		return errors.New("another operation is already running for the new session")
	}
	activeActions[sessionID] = struct{}{}
	actionSessions[actionID] = sessionID
	return nil
}

type phoneActionServices struct {
	sessions      *sessionruntime.SessionManagerControl
	daemonRuntime *RuntimeState
}

// The creation title and the rename a New action starts with. A phone that
// supplies no title gets the title the terminal would have derived, so a
// session started from either surface reads the same way in both. Only a
// title the person typed is a rename: the derived one must not hide the name
// the harness gives the session.
func newSessionTitles(title *string, projectDirectory *string, bundleID string, profileID string) (string, *string) {
	var typed *string
	if title != nil && strings.TrimSpace(*title) != "" {
		kept := *title
		typed = &kept
	}
	if typed == nil {
		return core.DefaultSessionTitle(projectDirectory, bundleID, profileID), nil
	}
	return *typed, clonedPointer(typed)
}

// recordUserPrompt queues history before the prompt is submitted.
func recordUserPrompt(_ context.Context, sessionID string, commandID string, text string) {
	store.EnqueueUserPrompt(sessionID, commandID, text)
}

func preparePhonePrompt(text string, images []server.ViewerPromptImage, files []core.FileAttachmentRef) ([]schema.ContentBlock, string, error) {
	prompt := server.PhonePromptBlocks(text, images, files)
	history := text
	if text == "" {
		encoded, err := json.Marshal(prompt)
		if err != nil {
			return nil, "", err
		}
		var blocks []json.RawMessage
		if err := json.Unmarshal(encoded, &blocks); err != nil || blocks == nil {
			return nil, "", errors.New("serialized prompt content is not an array")
		}
		history = core.MaterializedContentText(blocks)
	}
	return prompt, history, nil
}

func applyPhoneAction(ctx context.Context, controllerArg *controller.Controller, services phoneActionServices, action server.ControllerAction, actionID uint64, started *async.Unbounded[phoneActionStarted], control *phoneActionControl) error {
	switch action := action.(type) {
	case server.ControllerActionPushSubscribe:
		if _, err := store.Blocking(ctx, func() (struct{}, error) {
			return struct{}{}, store.PushSubscribe(action.Subscription, action.Language)
		}); err != nil {
			return err
		}
		return nil
	case server.ControllerActionPushRenew:
		if _, err := store.Blocking(ctx, func() (struct{}, error) {
			return struct{}{}, store.PushRenew(action.OldEndpoint, action.Subscription, action.Language)
		}); err != nil {
			return err
		}
		return nil
	case server.ControllerActionPushUnsubscribe:
		if _, err := store.Blocking(ctx, func() (struct{}, error) {
			return struct{}{}, store.PushUnsubscribe(action.Endpoint)
		}); err != nil {
			return err
		}
		return nil
	case server.ControllerActionPushTest:
		if _, err := store.Blocking(ctx, func() (struct{}, error) {
			return struct{}{}, store.PushTest(action.Endpoint)
		}); err != nil {
			return err
		}
		return nil
	case server.ControllerActionRecordOperatorActivity:
		services.daemonRuntime.RecordOperatorActivity(ctx)
		return nil
	case server.ControllerActionDismissLaunchFailure:
		services.daemonRuntime.dismissBrowserLaunchFailure(action.ID)
		return nil
	case server.ControllerActionSetOperatorAway:
		return services.daemonRuntime.SetOperatorAway(ctx, action.Away)
	case server.ControllerActionNew:
		workspaceID := action.WorkspaceID
		if workspaceID == "" {
			workspaces, err := store.ListWorkspaces()
			if err != nil {
				return err
			}
			switch len(workspaces) {
			case 1:
				workspaceID = workspaces[0].ID
			// Both are preconditions the caller can fix, so each says
			// so in its own words rather than becoming a generic 500.
			case 0:
				return core.RefusalPreconditionf("this instance has no workspace yet; create one before starting a session")
			default:
				return core.RefusalPreconditionf("this instance holds more than one workspace; name the one to start the session in")
			}
		}
		title, sessionTitleOverride := newSessionTitles(action.Title, action.ProjectDirectory, action.BundleID, action.ProfileID)
		published, publication := async.NewOneshot[async.Result[struct{}]]()
		if control.lifecycle == nil {
			panic("New action has a daemon create control")
		}
		request := client.CreateSessionRequest{
			DirectoryLaunch:       action.DirectoryLaunch,
			DiscoveredSource:      action.DiscoveredSource,
			RememberLaunchChoices: action.RememberLaunchChoices,
			RememberContainerSize: action.RememberContainerSize,
			CreateManagedWorktree: action.CreateManagedWorktree,
			At:                    action.At,
			Branch:                action.Branch,
			Base:                  action.Base,
			NoLaterHistory:        action.NoLaterHistory,
			Subagents:             action.Subagents,
			OracleChoice:          action.OracleChoice,
			Review:                action.Review,
			NoProjectMemory:       action.NoProjectMemory,
			NoGithubEvents:        action.NoGithubEvents,
			NoGithubCredentials:   action.NoGithubCredentials,
			NotificationsIgnored:  action.NotificationsIgnored,
			WorkCompleteIgnored:   action.WorkCompleteIgnored,
			InitialPrompt:         nil,
			WorkspaceID:           workspaceID,
			ProfileID:             action.ProfileID,
			Provider:              nil,
			BundleID:              action.BundleID,
			ProjectDirectory:      action.ProjectDirectory,
			TargetTemplateID:      action.TargetID,
			AdditionalMounts:      action.AdditionalMounts,
			Title:                 title,
			SessionTitleOverride:  sessionTitleOverride,
		}
		if action.ResourceAllocation != nil {
			request.ResourceAllocation = *action.ResourceAllocation
		}
		preparation := action.Preparation
		if preparation == nil {
			preparation = ctx
		}
		placement := &createPlacement{
			config:          action.LaunchConfig,
			expectedHarness: action.ExpectedHarness,
			createCommand:   action.CreateCommand,
			startupGroup:    action.StartupGroup,
		}
		registered, reviewNotice, createNotices, err := services.daemonRuntime.startCreateSessionInner(preparation, request, *control.lifecycle, publication, createDefaultsInteractive, action.DelegationFallback, placement, action.ContainerSizeOverride, action.GitURLCredentialsRemoved, action.InitialStartup...)
		if err != nil {
			return err
		}
		registeredSessionID := registered.Session.ID
		if err := started.Send(phoneActionStarted{
			actionID:      actionID,
			sessionID:     registeredSessionID,
			reviewNotice:  reviewNotice,
			createNotices: createNotices,
			published:     published,
		}); err != nil {
			return errors.New("phone server stopped before publishing session")
		}
		// The phone already has the published session. If the daemon stops
		// under this wait the next daemon finishes the create and updates
		// the record the phone shows, so that is no result, not a failure.
		lifecycle := control.lifecycle
		waiting, stopWaiting := context.WithCancel(ctx)
		defer stopWaiting()
		outcomes := make(chan createWait, 1)
		goLogged("create outcome wait", func() {
			outcomes <- services.daemonRuntime.waitCreateOutcome(waiting, registeredSessionID)
		})
		select {
		case outcome := <-outcomes:
			if failed, isFailed := outcome.(createWaitFailed); isFailed && lifecycle.shutdown.Err() == nil {
				return failed.value
			}
			return nil
		case <-lifecycle.shutdown.Done():
			return nil
		}
	case server.ControllerActionPrompt:
		release, err := services.daemonRuntime.EnsureSessionAwakeForInput(ctx, action.SessionID)
		if err != nil {
			return err
		}
		defer release()
		session, err := services.sessions.WaitForSession(ctx, action.SessionID, 5*time.Second)
		if err != nil {
			return err
		}
		commandID, err := phoneCommandID(action.CommandID, "phone-prompt")
		if err != nil {
			return err
		}
		prompt, history, err := preparePhonePrompt(action.Text, action.Images, action.Files)
		if err != nil {
			return err
		}
		handle := session.Client()
		if _, err := services.daemonRuntime.submitHumanPrompt(ctx, action.SessionID, &handle, commandID, prompt, &history, action.DismissPriorityItem); err != nil {
			return promptSubmissionError(err)
		}
		return nil
	case server.ControllerActionRunShell:
		release, err := services.daemonRuntime.EnsureSessionAwakeForInput(ctx, action.SessionID)
		if err != nil {
			return err
		}
		defer release()
		session, err := services.sessions.WaitForSession(ctx, action.SessionID, 5*time.Second)
		if err != nil {
			return err
		}
		commandID, err := phoneCommandID(action.CommandID, "phone-shell")
		if err != nil {
			return err
		}
		_, err = session.Submit(ctx, commandID, core.RelayCommandRunUserShell{Command: action.Command})
		return err
	case server.ControllerActionCancelShell:
		session, err := services.sessions.WaitForSession(ctx, action.SessionID, 5*time.Second)
		if err != nil {
			return err
		}
		commandID, err := core.NewCommandID("phone-cancel-shell")
		if err != nil {
			return err
		}
		_, err = session.Submit(ctx, commandID, core.RelayCommandCancelUserShell{ShellCommandID: action.ShellCommandID})
		return err
	case server.ControllerActionSuspend:
		return services.daemonRuntime.SuspendSessionWithConsent(ctx, action.SessionID, core.SuspendConsent{
			Interrupt:           action.Interrupt,
			DiscardUntracked:    action.DiscardUntracked,
			AbortOperations:     action.AbortOperations,
			WithoutCheckpoint:   action.WithoutCheckpoint,
			ConfirmNoCheckpoint: action.ConfirmNoCheckpoint,
			HistoryOnly:         action.HistoryOnly,
		})
	case server.ControllerActionDestroy:
		return services.daemonRuntime.ForceDestroySession(ctx, action.SessionID, controller.BranchDispositionKeep)
	case server.ControllerActionResume:
		panic("internal error: entered unreachable code: Resume is admitted by the phone control loop")
	case server.ControllerActionMove:
		outcome, err := services.daemonRuntime.MoveSession(ctx, *action.Request)
		if err != nil {
			return err
		}
		return finishPhoneLifecycleMove(outcome, "", nil)
	case server.ControllerActionOpen:
		return nil
	case server.ControllerActionCancelContainerUpgrade:
		return services.daemonRuntime.CancelContainerUpgrade(ctx, action.SessionID)
	case server.ControllerActionCancel:
		return errors.New("cancel actions must be handled by the phone control loop")
	case server.ControllerActionRemoveQueuedPrompt:
		session, err := services.sessions.Session(ctx, action.SessionID)
		if err != nil {
			return err
		}
		commandID, err := core.NewCommandID("phone-remove-prompt")
		if err != nil {
			return err
		}
		_, err = session.Submit(ctx, commandID, core.RelayCommandRemoveQueuedPrompt{QueuedCommandID: action.QueueID})
		return err
	case server.ControllerActionAskDecisionQuestion:
		_, err := services.daemonRuntime.AskDecisionQuestion(ctx, store.AskDecisionQuestionInput(action))
		return err
	case server.ControllerActionRespondDecision:
		_, err := services.daemonRuntime.RespondDecision(ctx, store.RespondDecisionInput{SessionID: action.SessionID, DecisionID: action.DecisionID, Kind: action.Kind, OptionID: action.OptionID, Note: action.Note})
		return err
	case server.ControllerActionRespondElicitation:
		err := services.daemonRuntime.TerminalRespondElicitation(ctx, action.SessionID, action.ElicitationID, action.Response)
		if client.IsElicitationNotPending(err) {
			// Another client answered between this answer's check against
			// the snapshot and its delivery. The question is settled, and
			// the conversation shows how.
			return nil
		}
		return err
	case server.ControllerActionRename:
		_, err := controllerArg.RenameSession(action.SessionID, action.Title)
		return err
	case server.ControllerActionStartReview:
		// The review host reads the worker's view, so a session that had to be
		// started must have reported first.
		release, started, err := services.daemonRuntime.ensureSessionAwake(ctx, action.SessionID)
		if err != nil {
			return err
		}
		defer release()
		if started {
			if err := waitForStartedWorker(ctx, services.sessions.Client(), action.SessionID); err != nil {
				return err
			}
		}
		// The refusal is a sentence for the person holding the phone --
		// "prompts are queued", "set [review] profile in config.toml" --
		// so it travels as a refusal: the phone shows that sentence and
		// the API answers 409 with it, not a 500 behind a log reference.
		if err := services.daemonRuntime.ReviewHost().Start(ctx, action.SessionID); err != nil {
			if refusal, ok := core.RefusalOf(err); ok {
				return refusal
			}
			return core.RefusalPrecondition(err.Error())
		}
		return nil
	case server.ControllerActionPriorityAction:
		_, err := services.daemonRuntime.priorityAction(ctx, action.PriorityAction)
		return err
	case server.ControllerActionDismissNotification:
		_, err := services.daemonRuntime.dismissNotification(ctx, action.SessionID, action.Target)
		return err
	case server.ControllerActionSetSessionNotificationsIgnored:
		return controllerArg.SetSessionNotificationsIgnored(action.SessionID, action.NotificationIgnoreChange)
	case server.ControllerActionTurnControl:
		if !server.IsTurnControlCommand(action.Command) {
			return errors.New("unsupported turn-control command")
		}
		session, err := services.sessions.Session(ctx, action.SessionID)
		if err != nil {
			return err
		}
		commandID, err := core.NewCommandID("phone-turn-control")
		if err != nil {
			return err
		}
		_, err = session.Submit(ctx, commandID, action.Command)
		return err
	case server.ControllerActionInterruptTurn:
		return services.daemonRuntime.interruptTurn(ctx, action.SessionID)
	case server.ControllerActionSetConfig:
		session, err := services.sessions.Session(ctx, action.SessionID)
		if err != nil {
			return err
		}
		commandID, err := core.NewCommandID("phone-set-config")
		if err != nil {
			return err
		}
		_, err = session.Submit(ctx, commandID, core.RelayCommandSetConfig{Key: action.Key, Value: action.Value})
		return err
	case server.ControllerActionSetPlanMode:
		// Which call turns plan mode on is a fact about the harness, so it
		// is asked of the shared decision rather than decided here or, far
		// worse, in the browser.
		record := controllerArg.State.Sessions.GetShared(action.SessionID)
		if record == nil {
			return fmt.Errorf("unknown session %s", action.SessionID)
		}
		harnessKind := record.HarnessKind
		handle, err := services.sessions.Session(ctx, action.SessionID)
		if err != nil {
			return err
		}
		snapshot := handle.CurrentView().Snapshot
		if snapshot == nil {
			return errors.New("the session has not reported what it supports yet")
		}
		operational := snapshot.Operational.Get()
		facts := core.AcpSessionFactsFromOperational(harnessKind, operational.Config, operational.ConfigOptions, operational.Modes)
		planControl, err := facts.PlanControl(action.Active)
		if err != nil {
			return errors.New(err.Error())
		}
		commandID, err := core.NewCommandID("phone-plan-mode")
		if err != nil {
			return err
		}
		return handle.Client().ApplyPlanControl(ctx, commandID, planControl)
	case server.ControllerActionChangeWorkspace:
		_, err := controllerArg.SetSessionWorkspace(action.SessionID, action.WorkspaceID)
		return err
	case server.ControllerActionSetContainerSettings:
		return errors.New("container settings requests use the settings confirmation handler")
	case server.ControllerActionUpgradeContainer:
		return services.daemonRuntime.UpgradeContainer(ctx, action.Request)
	case server.ControllerActionRestart:
		panic("internal error: entered unreachable code: Restart is admitted by the phone control loop")
	case server.ControllerActionInterruptAll:
		result, err := services.daemonRuntime.interruptAll(ctx, action.SessionID)
		if err != nil {
			return err
		}
		failed := len(result.Failures)
		// Report the number without exposing worker diagnostics. The
		// successfully interrupted members are already settling.
		if failed != 0 {
			return core.RefusalPreconditionf(
				"Could not interrupt %d of the tree's sessions. Open the remaining sessions to use their turn or goal controls, answer their questions, or stop them.",
				failed)
		}
		return nil
	// Refreshes are handled by the phone control loop, which owns the
	// pollers they nudge.
	case server.ControllerActionCheckAvailability, server.ControllerActionRefreshQuota, server.ControllerActionRefreshCapacity:
		return errors.New("refresh actions must be handled by the phone control loop")
	}
	// Rust's match is exhaustive. A variant added to the Go enum without a
	// decision here must not be silently accepted.
	panic(fmt.Sprintf("controller action %T has no phone action", action))
}

// phoneCommandID is the command id a phone supplied, or a new one with the
// prefix (`command_id.map_or_else(|| new_command_id(prefix), Ok)`).
func phoneCommandID(supplied *string, prefix string) (string, error) {
	if supplied != nil {
		return *supplied, nil
	}
	return core.NewCommandID(prefix)
}

type lifecycleLoggedError struct {
	err       error
	reference string
}

func (e *lifecycleLoggedError) Error() string { return e.err.Error() }
func (e *lifecycleLoggedError) Unwrap() error { return e.err }

func finishPhoneLifecycleResult(reply daemonLifecycleResult) error {
	switch reply := reply.(type) {
	case daemonLifecycleResultDone, daemonLifecycleResultDeferredCleanup:
		return nil
	case daemonLifecycleResultMove:
		return finishPhoneLifecycleMove(reply.value, reply.loggedReference, reply.viewerRefusal)
	case daemonLifecycleResultPark:
		return errors.New("not a session lifecycle operation")
	default:
		return errors.New("unexpected lifecycle outcome")
	}
}

func finishPhoneLifecycleMove(outcome core.MoveOutcome, loggedReference string, viewerRefusal *core.Refusal) error {
	switch outcome.Outcome {
	case "completed", "unchanged", "interrupted", core.MoveContainerResizeDeferred:
		return nil
	case "cancelled", "failed":
		// The daemon keeps detailed diagnostics in its durable
		// operation record. Only its safe recovery guidance is
		// copied into the phone action error, where the normal
		// failed-action path records a visible session error.
		recovery := "Inspect the session and retry Move or Resume with previous settings."
		if outcome.Recovery != nil {
			recovery = *outcome.Recovery
		}
		if outcome.Outcome == "cancelled" {
			return core.OperationCancelled("Move cancelled: " + recovery)
		}
		cause := errors.New("Move failed: " + recovery)
		if loggedReference != "" {
			return &lifecycleLoggedError{err: cause, reference: loggedReference}
		}
		if viewerRefusal != nil {
			return viewerRefusal.Wrap(cause)
		}
		return cause
	default:
		return fmt.Errorf("Move returned an unknown outcome: %s", outcome.Outcome)
	}
}
