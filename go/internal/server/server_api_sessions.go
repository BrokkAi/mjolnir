// Port of mj-server/src/server/api/sessions.rs.

package server

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"sync/atomic"
	"time"
	"unicode/utf16"

	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/buildcache"
	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/history"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

func checkoutProbeFailure(ctx context.Context, sessionID string, err error) error {
	if refusal, ok := core.RefusalOf(err); ok {
		return refusal
	}
	slog.DebugContext(ctx, "session checkout probe failed", "session_id", sessionID, "error", err)
	return ApiFailureUnavailable(core.GitStatusUnreadable.MessageIn(requestLocalizer(ctx)))
}

// sessionWorkingContext is `GET /api/v1/sessions/{session_id}/working-context`:
// a client.SessionWorkingContext. Extractors: Path<String>.
func sessionWorkingContext(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	sessionID := r.PathValue("session_id")
	if err := validatePublicID(sessionID); err != nil {
		return nil, err
	}
	backend, err := backend(state)
	if err != nil {
		return nil, err
	}
	working, err := backend.SessionWorkingContext(ctx, sessionID)
	if err != nil {
		return nil, checkoutProbeFailure(ctx, sessionID, err)
	}
	if working == nil {
		return nil, ApiFailureNotFoundf("no session %s", sessionID)
	}
	reply := *working
	if reply.Problem != "" {
		reply.Branch = reply.Problem.MessageIn(requestLocalizer(ctx))
	}
	return JSONResponse(http.StatusOK, reply), nil
}

// sessionGitStatus is `GET /api/v1/sessions/{session_id}/git-status`: a
// core.SessionGitStatus. Extractors: Path<String>.
func sessionGitStatus(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	sessionID := r.PathValue("session_id")
	if err := validatePublicID(sessionID); err != nil {
		return nil, err
	}
	backend, err := backend(state)
	if err != nil {
		return nil, err
	}
	status, err := backend.SessionGitStatus(ctx, sessionID)
	if err != nil {
		return nil, checkoutProbeFailure(ctx, sessionID, err)
	}
	if status == nil {
		return nil, ApiFailureNotFoundf("no session %s", sessionID)
	}
	reply := *status
	// Older dashboards hide the branch indicator only for these prefixes.
	// Current dashboards render Problem directly.
	if reply.Problem == core.GitStatusPlainFolder {
		reply.Branch = "not a git checkout"
	} else if reply.Problem != "" {
		reply.Branch = "unavailable: " + reply.Problem.MessageIn(requestLocalizer(ctx))
	}
	return JSONResponse(http.StatusOK, reply), nil
}

// stopBackgroundTask asks the live session actor to stop one task the current
// projection still shows. The snapshot check is intentionally repeated at
// admission time: a task may have completed, or lost its provider stop
// capability, between the browser rendering its button and the POST arriving
// (`POST /api/v1/sessions/{session_id}/background-tasks/stop`). Extractors:
// Path<String>, HeaderMap, Json<StopBackgroundTaskRequest>.
func stopBackgroundTask(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	sessionID := r.PathValue("session_id")
	request, err := ExtractJSON[StopBackgroundTaskRequest](r, false)
	if err != nil {
		return nil, err
	}
	if err := validatePublicID(sessionID); err != nil {
		return nil, err
	}
	// Task ids are opaque provider ids (the worker currently uses values such
	// as `terminal:<id>`), so they do not use the config id alphabet. The
	// request is still bounded and must name a task in the current snapshot.
	if request.BackgroundTaskID == "" || len(request.BackgroundTaskID) > 256 {
		return nil, ApiFailureBadRequestf("invalid background task id")
	}
	// Terminal controls can also name native agents, which are absent from
	// the viewer's task list. The actor validates those and stale task IDs.
	if !loopbackAuthenticated(state, r.Header) {
		snapshot := state.snapshotRx.Borrow()
		_, session, err := sessionView(state, &snapshot, sessionID)
		if err != nil {
			return nil, err
		}
		index := slices.IndexFunc(session.BackgroundTasks, func(task ViewerBackgroundTask) bool {
			return task.ID == request.BackgroundTaskID
		})
		if index < 0 {
			return nil, ApiFailureConflictf("background task is no longer running")
		}
		if !session.BackgroundTasks[index].CanStop {
			return nil, ApiFailureConflictf("background task cannot be stopped")
		}
	}
	backend, err := viewerBackend(state)
	if err != nil {
		return nil, err
	}
	stopped, err := backend.StopBackgroundTask(ctx, sessionID, request.BackgroundTaskID)
	if err != nil {
		return nil, err
	}
	if !stopped.Failed {
		return StatusResponse(http.StatusAccepted), nil
	}
	switch stopped.Err {
	case BackgroundTaskStopFailureSessionUnavailable:
		return nil, NewApiFailuref(http.StatusServiceUnavailable, "the live session is unavailable")
	default:
		// BackgroundTaskStopFailureProvider and BackgroundTaskStopFailureInternal.
		return nil, NewApiFailuref(http.StatusInternalServerError, "the provider could not stop this background task")
	}
}

// listSessions is `GET /api/v1/sessions`: a SessionListResponse. Extractors:
// Query<SessionListQuery> (deny_unknown_fields).
func listSessions(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	query, err := ExtractQuery[SessionListQuery](r, true)
	if err != nil {
		return nil, err
	}
	loginErrors := map[string]string{}
	if state.subagent != nil {
		messages, err := state.subagent.ProfileLoginErrors()
		if err != nil {
			return nil, ApiFailureFromError(ctx, err)
		}
		loginErrors = wordedLoginErrors(ctx, messages)
	}
	// A list has no session to miss, so it reads the daemon's newest view: a
	// session created a moment ago is listed before the watch catches up.
	snapshot, err := currentViewerSnapshot(state)
	if err != nil {
		return nil, err
	}
	sessions := make([]ApiSession, 0, snapshot.Sessions.Len())
	for record := range snapshot.Sessions.Iter() {
		if !query.All && record.isSubagentSession {
			continue
		}
		if query.WorkspaceID != nil && record.WorkspaceID != *query.WorkspaceID {
			continue
		}
		session := ApiSessionFromViewer(record, requestLocalizer(ctx))
		if loginError, found := loginErrors[session.ProfileID]; found {
			session.ProfileLoginError = &loginError
		}
		sessions = append(sessions, session)
	}
	return JSONResponse(http.StatusOK, SessionListResponse{Sessions: sessions}), nil
}

// getSession is `GET /api/v1/sessions/{session_id}`: an ApiSession.
// Extractors: Path<String>.
func getSession(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	sessionID := r.PathValue("session_id")
	var session ApiSession
	var enforcement *core.ExecutionEnforcement
	{
		snapshot := state.snapshotRx.Borrow()
		_, record, err := sessionView(state, &snapshot, sessionID)
		if err != nil {
			return nil, err
		}
		session = ApiSessionFromViewer(record, requestLocalizer(ctx))
		// Like the public session error, this omits raw runtime errors that
		// can contain hostnames and paths. Publish the stages and relay state.
		session.Operation = nil
		if record.Operation != nil {
			operation := *record.Operation
			operation.Notice = nil
			session.Operation = &operation
		}
		session.Relay = nil
		if record.RelayState != nil {
			session.Relay = &RelayHealth{State: *record.RelayState}
		}
		enforcement = record.ExecutionEnforcement
	}
	if backend, err := backend(state); err == nil {
		session.LiveCheckpointPublishedAt, err = backend.LiveCheckpointPublishedAt(ctx, sessionID)
		if err != nil {
			return nil, ApiFailureFromError(ctx, err)
		}
		loginErrors, err := backend.ProfileLoginErrors()
		if err != nil {
			return nil, ApiFailureFromError(ctx, err)
		}
		session.ProfileLoginError = nil
		if loginError, found := loginErrors[session.ProfileID]; found {
			worded := loginError.In(requestLocalizer(ctx))
			session.ProfileLoginError = &worded
		}
		turn, err := backend.TurnState(ctx, sessionID)
		if err != nil {
			return nil, ApiFailureFromError(ctx, err)
		}
		if turn != nil && turn.LastTurnOutcome != nil {
			localizer := requestLocalizer(ctx)
			if diagnostic := turn.LastTurnOutcome.DiagnosticIn(localizer); diagnostic != nil {
				session.LastTurnDiagnostic = diagnostic
			}
			outcome := apiTurnOutcome(*turn.LastTurnOutcome, localizer)
			session.LastTurnOutcome = &outcome
		}
		handle, err := backend.SessionHandle(ctx, sessionID)
		if err != nil {
			return nil, ApiFailureFromError(ctx, err)
		}
		if handle != nil {
			view := handle.View()
			if view.Snapshot != nil {
				operational := view.Snapshot.Operational.Get()
				// Use the setter's live configuration source; the dashboard can lag.
				harness, err := core.ParseHarnessKind(session.HarnessKind)
				if err != nil {
					return nil, ApiFailureFromError(ctx, err)
				}
				options := SessionConfigView(harness, operational)
				FilterPolicyConfigOptions(&options, enforcement, operational.ConfigOptions)
				if len(operational.ConfigOptions) > 0 {
					session.ConfigOptions = options
				}
				if view.Connected {
					work := sessionruntime.ApiBackgroundWorkFrom(operational)
					session.BackgroundWork = &work
					if operational.Assessment != nil {
						assessment := core.SummaryFrom(operational.Assessment)
						session.Assessment = &assessment
					}
				}
			}
		}
	}
	return JSONResponse(http.StatusOK, session), nil
}

// requestedContainerSize is the size the caller named: a whole allocation when
// both fields are given, otherwise the one field for the daemon to complete
// from the default size. With neither, the session takes the default.
func requestedContainerSize(cpus, memoryBytes *uint64) (*core.SessionResourceAllocation, core.ContainerSizeOverride) {
	if cpus == nil || memoryBytes == nil {
		return nil, core.ContainerSizeOverride{Cpus: cpus, MemoryBytes: memoryBytes}
	}
	allocation := core.SessionResourceAllocation(core.SessionResourceAllocationContainer{Cpus: *cpus, MemoryBytes: *memoryBytes})
	return &allocation, core.ContainerSizeOverride{}
}

// createPreparation cancels disposable work without changing the result of
// an accepted mutation into a retryable handoff refusal.
func (state *serverState) createPreparation(ctx context.Context) (context.Context, context.CancelFunc) {
	preparation, cancel := context.WithCancel(ctx)
	if state.shutdown == nil {
		return preparation, cancel
	}
	stop := context.AfterFunc(state.shutdown, cancel)
	return preparation, func() {
		stop()
		cancel()
	}
}

// discoverProject finds the project source of a directory on the controller
// host, and whether credentials were stripped from its remote URL.
func (state *serverState) discoverProject(ctx context.Context, directory, targetID string) (source string, stripped bool, err error) {
	if err := core.ValidateAbsoluteInput(directory); err != nil {
		return "", false, ApiFailureBadRequestf("invalid `project_directory`: %v", err)
	}
	type lookup struct {
		source   string
		stripped bool
		err      error
	}
	if state.upgradeGate.IsDraining() {
		return "", false, ApiFailureHandoff()
	}
	probe, cancel := context.WithCancel(ctx)
	defer cancel()
	draining, stop := state.upgradeGate.CancelOnDrain(probe, cancel)
	defer stop()
	found, err := core.SpawnBlockingIn(probe, func() lookup {
		executor := core.NewCancellableProcessExecutor(new(atomic.Bool)).WithCancellation(probe)
		resolved, err := buildcache.ResolveTargetInputPath(core.TargetTemplateLocalBare{}, directory, executor)
		if err != nil {
			return lookup{err: err}
		}
		source, stripped, err := core.DiscoverCheckoutSource(resolved, executor)
		return lookup{source: source, stripped: stripped, err: err}
	}).Join(context.WithoutCancel(probe))
	if state.shutdown != nil && state.shutdown.Err() != nil {
		return "", false, apiFailureShutdown(state)
	}
	if err != nil {
		return "", false, ApiFailureUnavailablef("project lookup failed: %v", err)
	}
	select {
	case <-draining:
		return "", false, ApiFailureHandoff()
	default:
	}
	if ctx.Err() != nil {
		return "", false, ctx.Err()
	}
	if found.err == nil {
		return found.source, found.stripped, nil
	}
	// A directory that is missing or is not a repository is refused in the
	// words a bundle's local source gets, naming the directory as sent.
	var unavailable core.RepositoryUnavailable
	if errors.As(found.err, &unavailable) {
		switch unavailable.(type) {
		case core.RepositoryUnavailableDirectory:
			found.err = core.RefusalUnusablef("local repository path %s does not exist", core.RustDebugString(directory)).Wrap(found.err)
		case core.RepositoryUnavailableNotRepository:
			found.err = core.RefusalUnusablef("%s is not a Git repository; choose another directory", core.RustDebugString(directory)).Wrap(found.err)
		}
	}
	if refusal, refused := core.RefusalOf(found.err); refused {
		return "", false, ApiFailureBadRequestf(
			"Could not discover a project in %s for target %s: %v. Supply a `bundle_id`, or use a bare target to open the directory.",
			directory, core.RustDebugString(targetID), refusal)
	}
	return "", false, fmt.Errorf("discover the project in %s: %w", directory, found.err)
}

// cancelNewSession never waits for preparation. Registration and cancellation
// compete for the same primary key, even when the launch has yet to arrive.
func cancelNewSession(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	request, err := ExtractJSON[CancelNewSessionRequest](r, true)
	if err != nil {
		return nil, err
	}
	id := request.CommandID
	if err := validatePublicIDField("command_id", id); err != nil {
		return nil, err
	}
	return runAdmittedMutation(ctx, state, "cancel session creation", func(context.Context) (*Response, error) {
		receipt, err := store.CancelCreateCommand(id)
		if err != nil {
			return nil, err
		}
		answer := CancelNewSessionResponse{CommandID: id, Outcome: "cancelled"}
		if receipt.Status == store.CreateStatusCancelled {
			// Retries need not wait for a stalled launch to see the receipt.
			if pending, ok := state.creating.LoadAndDelete(id); ok {
				close(pending.(chan struct{}))
			}
		} else {
			status := string(receipt.Status)
			answer.Outcome = "created"
			answer.SessionID = &receipt.SessionID
			answer.SessionStatus = &status
		}
		return JSONResponse(http.StatusOK, answer), nil
	})
}

// Serialize preparation for one producer ID so a competing request cannot
// lose to the winner's quota or capacity reservation. The database primary
// key is authoritative across listeners and daemon replacement. The returned
// function reports whether a committed cancellation already woke the waiters.
func (state *serverState) beginCreateCommand(ctx context.Context, id string) (finish func() bool, err error) {
	done := make(chan struct{})
	for {
		current, busy := state.creating.LoadOrStore(id, done)
		if !busy {
			return func() bool {
				if !state.creating.CompareAndDelete(id, done) {
					return true
				}
				close(done)
				return false
			}, nil
		}
		select {
		case <-current.(chan struct{}):
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
}

func cancelledLaunch(id string) error {
	return ApiFailureConflictf("The launch for `command_id` %s was cancelled. Choose a new ID.", id)
}

func replayCreateCommand(ctx context.Context, command *store.CreateCommand) (*Response, error) {
	receipt, err := store.LookupCreateCommand(command.ID)
	if err != nil {
		return nil, ApiFailureFromError(ctx, err)
	}
	if receipt == nil {
		return nil, nil
	}
	if receipt.Status == store.CreateStatusCancelled {
		return nil, cancelledLaunch(command.ID)
	}
	if receipt.Status == store.CreateStatusDestroyed {
		return nil, ApiFailureConflictf("Session %s for `command_id` %s was destroyed. Choose a new ID.", receipt.SessionID, command.ID)
	}
	if receipt.Status == store.CreateStatusExported {
		return nil, ApiFailureConflictf("Session %s for `command_id` %s was exported with its workspace. Check the destination instance.", receipt.SessionID, command.ID)
	}
	if receipt.Digest != command.Digest {
		return nil, ApiFailureConflictf("The `command_id` %s already created session %s with a different request.", command.ID, receipt.SessionID)
	}
	return JSONResponse(http.StatusCreated, StartSessionResponse{SessionID: receipt.SessionID}), nil
}

// startSession creates a session, and hands its first prompt to the backend
// to submit once the harness is ready (`POST /api/v1/sessions`).
//
// Creation answers as soon as the controller has published an id, because
// provisioning a target takes minutes and the caller's next call is a wait.
// The prompt is therefore not submitted here; the backend follows the session
// up and records the turn it became, which `wait` reads. Extractors:
// Json<StartSessionRequest> (deny_unknown_fields, review decoded with
// deserializeAPISessionReview); it answers 201 with a StartSessionResponse.
func startSession(ctx context.Context, state *serverState, r *http.Request) (response *Response, failure error) {
	request, err := ExtractJSON[StartSessionRequest](r, true)
	if err != nil {
		return nil, err
	}
	var command *store.CreateCommand
	if request.CommandID != nil {
		id := *request.CommandID
		if err := validatePublicIDField("command_id", id); err != nil {
			return nil, err
		}
		// Hash the typed input before resolving defaults or picking a profile.
		body, err := json.Marshal(request)
		if err != nil {
			return nil, ApiFailureFromError(ctx, err)
		}
		command = &store.CreateCommand{ID: id, Digest: fmt.Sprintf("%x", sha256.Sum256(body))}
		finish, err := state.beginCreateCommand(ctx, id)
		if err != nil {
			return nil, err
		}
		defer func() {
			// Preparation itself can fail after cancellation, before the
			// controller has a chance to reject the registration.
			if finish() {
				response, failure = nil, cancelledLaunch(id)
			}
		}()
		if replay, err := replayCreateCommand(ctx, command); err != nil || replay != nil {
			return replay, err
		}
	}
	if request.LocalProject && (request.ProjectDirectory == nil || request.BundleID != nil) {
		return nil, ApiFailureBadRequestf("`local_project` requires `project_directory` without `bundle_id`")
	}
	if request.Harness != nil {
		if request.ProfileID != nil {
			return nil, ApiFailureBadRequestf("harness conflicts with `profile_id`")
		}
		if request.Model == nil || strings.TrimSpace(*request.Model) == "" {
			return nil, ApiFailureBadRequestf("harness requires a model")
		}
	}
	launch, err := state.sessionLaunch(ctx)
	if err != nil {
		return nil, ApiFailureFromError(ctx, err)
	}
	if request.Prompt != nil {
		if err := validatePromptText(*request.Prompt, false); err != nil {
			return nil, err
		}
	}
	backend := launch.Backend
	if backend == nil {
		return nil, apiErrorControllerUnavailable()
	}
	profileHint, target, err := resolveLaunch(ctx, state, launch.View, &request)
	if err != nil {
		return nil, err
	}
	targetID := target.ID
	// An unnamed profile plus a named model is the CLI's model-first path.
	// Consider every configured, usable profile; a saved default profile is
	// only the ordering anchor for candidates without a usable draw weight.
	// A reservation not committed to a session is released.
	var modelSelection *SubagentSelection
	committed := false
	defer func() {
		if modelSelection != nil && !committed {
			modelSelection.Reservation.CommitSession(nil)
		}
	}()
	if request.ProfileID == nil {
		bundleID := ""
		if request.BundleID != nil {
			bundleID = *request.BundleID
		}
		// This route takes no attached directories.
		host := NewSessionHost(targetID, bundleID, request.ProjectDirectory, nil, request.NoGithubCredentials)
		switch {
		case request.Model != nil:
			selection, err := resolveSessionModelProfileSelection(ctx, host, backend, profileHint, *request.Model, request.Effort, request.Harness)
			if err != nil {
				return nil, err
			}
			modelSelection = &selection
			if request.Harness != nil && selection.SelectedHarness != *request.Harness {
				return nil, ApiFailureConflictf("selected profile %s does not use harness %s", selection.ProfileID, *request.Harness)
			}
		case request.Effort == nil:
			subagents, err := backend.SubagentConfig(ctx)
			if err != nil {
				return nil, ApiFailureFromError(ctx, err)
			}
			if subagents.PrimaryConfigured() {
				selection, err := ResolvePrimarySessionSelection(ctx, host, backend, profileHint, subagents.PrimaryChoices(), request.Subagents)
				if err != nil {
					return nil, err
				}
				modelSelection = &selection
			}
		}
	}
	var profileID string
	switch {
	case modelSelection != nil:
		profileID = modelSelection.ProfileID
	case profileHint != nil:
		profileID = *profileHint
	default:
		return nil, ApiFailureBadRequestf("name a `profile_id` or model; this instance has no saved default to fall back on")
	}
	if modelSelection == nil && (request.Model != nil || request.Effort != nil) {
		choices, err := backend.ProfileConfig(ctx, profileID, request.Model, false)
		if err != nil {
			return nil, discoveryFailure(ctx, "profile discovery failed", err)
		}
		if ValidateSelectors(&choices, request.Model, request.Effort) != nil {
			choices, err = backend.ProfileConfig(ctx, profileID, request.Model, true)
			if err != nil {
				return nil, discoveryFailure(ctx, "profile discovery failed", err)
			}
		}
		if err := ValidateSelectors(&choices, request.Model, request.Effort); err != nil {
			return nil, err
		}
	}
	if request.NoLaterHistory && request.At == nil {
		return nil, ApiFailureBadRequestf("`no_later_history` requires `at`: it limits the history of that checkout")
	}
	workspaceID, err := workspaceForNewSession(ctx, backend, request.WorkspaceID)
	if err != nil {
		return nil, err
	}
	if request.Title != nil {
		if err := validateTitle(*request.Title); err != nil {
			return nil, err
		}
	}
	// Directory interpretation belongs to the same target as registration.
	bare := target.RequiresProjectDirectory
	if (request.Cpus != nil || request.MemoryBytes != nil) && target.ResourceAllocationKind != core.ResourceAllocationKindContainer {
		return nil, ApiFailureBadRequestf(
			"target \"%s\" is not a container target; `cpus` and `memory_bytes` size container sessions only", targetID)
	}

	preparation, stop := state.createPreparation(ctx)
	defer stop()
	var bundleID, source string
	stripped := false
	// An initially bare directory belongs to the target, possibly over SSH.
	directoryLaunch := request.BundleID == nil && request.ProjectDirectory != nil && !bare
	switch {
	case request.BundleID != nil:
		bundleID = *request.BundleID
	case directoryLaunch:
		if request.CreateManagedWorktree != nil && *request.CreateManagedWorktree {
			return nil, ApiFailureBadRequestf("managed worktree creation requires a bare Git project")
		}
		if err := requireListedWorkspace(ctx, state, workspaceID); err != nil {
			return nil, err
		}
		if !request.LocalProject {
			source, stripped, err = state.discoverProject(preparation, *request.ProjectDirectory, targetID)
			if err != nil {
				return nil, err
			}
		}
	case request.ProjectDirectory == nil && !bare:
		return nil, ApiFailureBadRequestf("supply `bundle_id` or a `project_directory` on the controller host containing a Git checkout with a network remote")
	case request.ProjectDirectory == nil:
		return nil, ApiFailureBadRequestf("supply `bundle_id`, `project_directory`, or both")
	}
	resourceAllocation, sizeOverride := requestedContainerSize(request.Cpus, request.MemoryBytes)
	created := ControllerActionNew{
		Preparation:              preparation,
		LaunchConfig:             launch.Config,
		DirectoryLaunch:          directoryLaunch,
		DiscoveredSource:         source,
		GitURLCredentialsRemoved: stripped,
		RememberLaunchChoices:    false,
		RememberContainerSize:    request.RememberContainerSize,
		CreateManagedWorktree:    request.CreateManagedWorktree,
		At:                       request.At,
		Branch:                   request.Branch,
		Base:                     request.Base,
		NoLaterHistory:           request.NoLaterHistory,
		Subagents:                request.Subagents,
		OracleChoice:             request.OracleChoice,
		Review:                   request.Review,
		NoProjectMemory:          request.NoProjectMemory,
		NoGithubEvents:           request.NoGithubEvents,
		NoGithubCredentials:      request.NoGithubCredentials,
		NotificationsIgnored:     request.NotificationsIgnored,
		WorkCompleteIgnored:      request.WorkCompleteIgnored,
		WorkspaceID:              workspaceID,
		ProfileID:                profileID,
		BundleID:                 bundleID,
		TargetID:                 targetID,
		ResourceAllocation:       resourceAllocation,
		ContainerSizeOverride:    sizeOverride,
		Title:                    request.Title,
		ProjectDirectory:         request.ProjectDirectory,
		AdditionalMounts:         nil,
		DirtyAck:                 nil,
	}
	if modelSelection != nil {
		created.ExpectedHarness = &modelSelection.SelectedHarness
		created.DelegationFallback = modelSelection.DelegationFallback
	}
	followup := store.StartFollowup{Model: request.Model, Effort: request.Effort, Prompt: request.Prompt}
	if modelSelection != nil {
		followup.Model = &modelSelection.Model
		if modelSelection.Effort != nil {
			followup.Effort = modelSelection.Effort
		}
	}
	if command != nil {
		group, err := core.NewCommandID("api-startup")
		if err != nil {
			return nil, ApiFailureFromError(ctx, err)
		}
		created.CreateCommand = command
		created.StartupGroup = &group
		created.InitialStartup = store.APIFollowupSteps(group, followup)
	}
	if err := launch.validate(ctx, created); err != nil {
		return nil, err
	}
	var action ControllerAction = created
	identifyRawProject(&action)

	reply, outcomeRx := async.NewOneshot[ActionOutcome]()
	if err := state.actionTx.Send(ctx, ControllerRequest{Action: action, Reply: reply}); err != nil {
		return nil, ApiFailureUnavailablef("the controller is not accepting actions")
	}
	replyCtx := ctx
	if command != nil {
		// Disconnect still cancels preparation. Once the writer takes over,
		// keep ownership until registration has answered.
		replyCtx = context.WithoutCancel(ctx)
	}
	outcome, err := outcomeRx.Recv(replyCtx)
	if err != nil {
		return nil, ApiFailureUnavailablef("the controller dropped this action")
	}
	if rejection := outcome.rejection(); rejection != nil {
		if command != nil {
			if replay, err := replayCreateCommand(ctx, command); err != nil || replay != nil {
				return replay, err
			}
		}
		return nil, apiFailureFromApiError(rejection)
	}
	accepted, ok := outcome.(ActionOutcomeAccepted)
	if !ok || accepted.ID == nil {
		return nil, NewApiFailure(http.StatusInternalServerError, "the controller accepted the session but published no id") //l10n:ignore internal invariant: the controller broke its own contract
	}
	sessionID := *accepted.ID

	if modelSelection != nil {
		committed = true
		modelSelection.Reservation.CommitSession(&sessionID)
	} else {
		backend.QuotaTelemetryStore().RecordCommittedPlacement(sessionID, profileID, "primary", int64(core.EpochSeconds()))
	}
	if command == nil {
		if err := backend.StartFollowup(ctx, sessionID, followup); err != nil {
			return nil, ApiFailureFromError(ctx, err)
		}
	}
	notice := accepted.NoticeIn(requestLocalizer(ctx))
	return JSONResponse(http.StatusCreated, StartSessionResponse{SessionID: sessionID, TurnID: nil, Notice: notice}), nil
}

// UnmarshalJSON reads a start request as serde derives it, refusing unknown
// members, with the review member read through deserializeAPISessionReview
// (serde's `deserialize_with`): a sealed interface that plain decoding cannot
// fill.
func (r *StartSessionRequest) UnmarshalJSON(data []byte) error {
	type plain StartSessionRequest
	var members map[string]json.RawMessage
	if err := json.Unmarshal(data, &members); err != nil || members == nil {
		// Not an object: the struct decoder gives serde's own refusal.
		var decoded plain
		return core.SerdeDecodeStruct(data, &decoded, true)
	}
	rawReview, hasReview := members["review"]
	delete(members, "review")
	rest, err := json.Marshal(members)
	if err != nil {
		return err
	}
	var decoded plain
	if err := core.SerdeDecodeStruct(rest, &decoded, true); err != nil {
		return err
	}
	if hasReview {
		review, err := deserializeAPISessionReview(rawReview)
		if err != nil {
			return err
		}
		decoded.Review = review
	}
	*r = StartSessionRequest(decoded)
	return nil
}

// resolveLaunch resolves the profile and target for a new session.
//
// A caller may leave either identifier unnamed, and the two resolve
// independently, so naming a profile while taking the saved default target is
// allowed. Model-first requests may also leave the profile unnamed without a
// saved default: that value is only a quota tie-break anchor. The target must
// still be named or saved. Resolution happens here rather than in the
// controller so that every caller of this route behaves the same way and the
// controller always receives two explicit identifiers.
//
// A saved default can name something the user has since deleted. That is
// worth its own sentence: the caller named nothing, so "unknown profile" alone
// would read as though it had.
func resolveLaunch(ctx context.Context, state *serverState, snapshot *ViewerSnapshot, request *StartSessionRequest) (profile *string, target *ViewerTarget, err error) {
	saved := savedDefault(state.preferencesPath)
	modelFirst := request.ProfileID == nil && request.Model != nil
	autoPrimary := request.ProfileID == nil && request.Model == nil && request.Effort == nil && snapshot.PrimaryConfigured
	profiles := make([]string, 0, len(snapshot.Profiles))
	for _, profile := range snapshot.Profiles {
		profiles = append(profiles, profile.ID)
	}
	targets := make([]string, 0, len(snapshot.Targets))
	for _, candidate := range snapshot.Targets {
		if !candidate.RuntimeMissing {
			targets = append(targets, candidate.ID)
		}
	}
	profileID, targetID, open := ResolveLaunchChoices(
		request.ProfileID, request.TargetID, !(modelFirst || autoPrimary), profiles, targets, saved)
	if open != nil {
		var labels []string
		for _, choice := range open {
			labels = append(labels, choice.Describe("a `"+choice.Field+"`"))
		}
		return nil, nil, ApiFailureBadRequest(fmt.Sprintf(
			"name %s; this instance has no saved default to fall back on", strings.Join(labels, " and "))) //l10n:ignore the labels contain English candidate descriptions
	}
	if !modelFirst && profileID != nil {
		var refusal error
		if request.ProfileID != nil {
			refusal = requireNamedProfile(snapshot, *profileID)
		} else {
			_, refusal = requireProfile(snapshot, *profileID)
		}
		if refusal != nil {
			if request.ProfileID != nil {
				return nil, nil, ApiFailureFromError(ctx, refusal)
			}
			return nil, nil, ApiFailureBadRequestf(
				"the saved default names an unknown profile \"%s\"; name a `profile_id`", *profileID)
		}
	}
	if _, refusal := requireTarget(snapshot, targetID); refusal != nil {
		// A configured runtime that takes no work is refused with its own
		// reason, which names it, wherever the id came from.
		if _, configured := snapshot.TargetRefusals[targetID]; request.TargetID != nil || configured {
			return nil, nil, ApiFailureFromError(ctx, refusal)
		}
		return nil, nil, ApiFailureBadRequestf(
			"the saved default names an unknown target \"%s\"; name a `target_id`", targetID)
	}
	// A target whose runtime is not on this host is refused by name, with
	// the reason, whether the caller named it or took it from the default.
	target, err = requireLaunchableTarget(snapshot, targetID)
	if err != nil {
		return nil, nil, err
	}
	return profileID, target, nil
}

// resume resumes a stopped session from its checkpoint
// (`POST /api/v1/sessions/{session_id}/resume`).
//
// This is the same operation the terminal's Resume wizard and the viewer's
// resume card run: the request becomes ControllerActionResume, which the
// daemon's one resume implementation performs, with its repository preflight,
// its conversions, and its cross-harness handoff. Nothing about resuming is
// reimplemented here.
//
// Like creation, it answers as soon as the action is admitted: restoring an
// archive onto a fresh target takes minutes, so the caller's next call is a
// wait, not a held-open request. Extractors: Path<String>,
// Option<Json<ResumeSessionRequest>> (an absent body is the default request).
func resume(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	sessionID := r.PathValue("session_id")
	body, err := ExtractOptionalJSON[ResumeSessionRequest](r, true)
	if err != nil {
		return nil, err
	}
	var request ResumeSessionRequest
	if body != nil {
		request = *body
	}
	var action ControllerAction
	var response ResumeSessionResponse
	{
		snapshot := state.snapshotRx.Borrow()
		_, session, err := sessionView(state, &snapshot, sessionID)
		if err != nil {
			return nil, err
		}
		if refusal := recoveryRefusal(session); refusal != nil {
			return nil, refusal
		}
		// A live session or retained Move needs daemon-side loss classification.
		// Other sessions with no recovery source can still be refused immediately.
		if !session.Lifecycle.IsDashboardVisible() &&
			!(session.MoveRecovery != nil && session.MoveRecovery.EnvironmentRetained) &&
			!session.HasResumeSource() {
			return nil, missingResumeSource(session)
		}
		resolved := func(named *string, recorded, field string) (string, error) {
			switch {
			case named != nil:
				return *named, nil
			case recorded != "":
				return recorded, nil
			}
			return "", ApiFailureBadRequestf("this session records no %s; name one in the request", field)
		}
		workspaceID, err := resolved(request.WorkspaceID, session.WorkspaceID, "workspace_id")
		if err != nil {
			return nil, err
		}
		profileID, err := resolved(request.ProfileID, session.ProfileID, "profile_id")
		if err != nil {
			return nil, err
		}
		targetID, err := resolved(request.TargetID, session.TargetID, "target_id")
		if err != nil {
			return nil, err
		}
		queue := core.ResumeQueueDispositionStart
		if request.Queue != nil {
			queue = *request.Queue
		}
		action = ControllerActionResume{
			SessionID:   sessionID,
			WorkspaceID: workspaceID,
			ProfileID:   profileID,
			TargetID:    targetID,
			Queue:       queue,
			// Attached directories and resource sizing are not part of this
			// request: the controller's resume inherits the session's own
			// when they are absent, which is what a caller continuing a
			// session wants.
			AdditionalMounts:   nil,
			ResourceAllocation: nil,
			// The daemon accepts it only for a stopped attached session whose
			// recorded directory is confirmed missing.
			ProjectDirectory:        request.ProjectDirectory,
			RestoreUncommittedEdits: request.RestoreUncommittedEdits,
		}
		response = ResumeSessionResponse{
			SessionID:   sessionID,
			WorkspaceID: workspaceID,
			ProfileID:   profileID,
			TargetID:    targetID,
		}
	}
	if _, err := sendAction(ctx, state, action); err != nil {
		return nil, err
	}
	awaitResumeStarted(ctx, state, sessionID)
	return JSONResponse(http.StatusAccepted, response), nil
}

// resumeStartTimeout is how long the resume route waits for the daemon to take
// the session before answering anyway. Registering the operation costs one
// state load, so this is slack rather than a real wait.
const resumeStartTimeout = 10 * time.Second

// awaitResumeStarted waits until the session is visibly a resume in progress.
//
// Creation answers only once the controller has published its session, so a
// caller's next call always sees it. A resume has the same requirement for the
// opposite reason: until the daemon registers the operation, the session still
// reads as plain `stopped`, and a `wait` issued in between would answer
// `stopped` about a session that is on its way up. This waits for the
// operation to appear rather than making every client sleep.
//
// It gives up quietly: the action is already accepted, and a resume that
// failed before it started is reported by the session's own state.
func awaitResumeStarted(ctx context.Context, state *serverState, sessionID string) {
	snapshotRx := state.snapshotRx.Clone()
	defer snapshotRx.Close()
	deadline := time.NewTimer(resumeStartTimeout)
	defer deadline.Stop()
	for {
		snapshot := snapshotRx.BorrowAndUpdate()
		session, found := snapshot.Sessions.Get(sessionID)
		if !found || session.Operation != nil || session.Lifecycle.IsDashboardVisible() {
			return
		}
		waitStarted := time.Now()
		select {
		case <-snapshotRx.ChangedReady():
			RecordRequestWait(ctx, time.Since(waitStarted))
			if snapshotRx.Changed(ctx) != nil {
				return
			}
		case <-deadline.C:
			RecordRequestWait(ctx, time.Since(waitStarted))
			return
		case <-state.shutdown.Done():
			RecordRequestWait(ctx, time.Since(waitStarted))
			return
		case <-ctx.Done():
			RecordRequestWait(ctx, time.Since(waitStarted))
			return
		}
	}
}

// sessionsResumeRefusal is why a session cannot be resumed, in words the
// caller can act on (Rust: `#[cfg(test)]`, used by the route tests).
func sessionsResumeRefusal(session *ViewerSession) string {
	// The same Move facts that withdrew the Resume capability.
	if recovery := session.MoveRecovery; recovery != nil && recovery.EnvironmentRetained && !session.Lifecycle.IsDashboardVisible() {
		if recovery.CheckpointRetained {
			return fmt.Sprintf(
				"a failed Move keeps this session's environment, so Resume would recreate it; retry the Move to %s / %s instead, or destroy the session",
				recovery.DestinationProfileID, recovery.DestinationTargetTemplateID)
		}
		return "a failed Move keeps this session's environment but lost the checkpoint a retry or Resume would restore; destroy the session"
	}
	switch session.Lifecycle {
	case sessionruntime.ViewerLifecycleCategorySuspending:
		return "this session is suspending; wait until it is suspended, then resume it"
	case sessionruntime.ViewerLifecycleCategoryStarting:
		return "this session is still starting; it does not need to be resumed"
	case sessionruntime.ViewerLifecycleCategoryLive:
		return "this session is already running; to restart it, suspend it first (`" + core.MjCommand("suspend") + "`), then resume it"
	default:
		// Suspended and Failed.
		if !session.HasResumeSource() {
			return missingResumeSource(session).Message
		}
		return "this session has an operation running; wait for it to finish, then resume"
	}
}

func recoveryRefusal(session *ViewerSession) *ApiFailure {
	if refusal, ok := session.Verdict.RecoveryHold().Refusal(session.ID, session.Verdict.Transition); ok {
		return NewApiFailureMsg(http.StatusConflict, refusal.Words())
	}
	return nil
}

// missingResumeSource is why Resume refuses a session with nothing to
// resume from, and what can be done with it instead. A borrowing sub-agent
// that still holds a recovery copy gets Resume's own refusal. Each case is
// one whole message, worded in the language of the request it answers.
func missingResumeSource(session *ViewerSession) *ApiFailure {
	if refusal := recoveryRefusal(session); refusal != nil {
		return refusal
	}
	if session.BorrowedWorkspace && session.HasCheckpoint {
		return NewApiFailureMsg(http.StatusConflict, core.BorrowedRecoveryRefusal().Words())
	}
	destroy := core.MjCommand("destroy --session " + session.ID)
	if session.Lifecycle != sessionruntime.ViewerLifecycleCategoryFailed {
		if session.Capabilities.Destroy {
			return ApiFailureConflictf("this session has no checkpoint to resume from. Remove it with `%s`.", destroy)
		}
		return ApiFailureConflictf("this session has no checkpoint to resume from.")
	}
	if session.Capabilities.Destroy {
		return failedSessionConflict(session, l10n.Msg("this session has no checkpoint to resume from, because it failed before it saved one. Remove it with `%s`.", destroy))
	}
	return failedSessionConflict(session, l10n.Msg("this session has no checkpoint to resume from, because it failed before it saved one."))
}

// Prompt and Resume include the launch failure in the reader's language
// when the recorded words still match the failure.
func failedSessionConflict(session *ViewerSession, reason l10n.Message) *ApiFailure {
	if session.LaunchError != nil {
		var detail any = *session.LaunchError
		if words := session.LaunchErrorWords; words != nil && words.English() == *session.LaunchError {
			detail = *words
		}
		reason = l10n.Msg("%s It failed with: %s", reason, detail)
	}
	return NewApiFailureMsg(http.StatusConflict, reason)
}

// SessionWiki.

const (
	// defaultBriefChars is the size of the briefing a caller gets when it names
	// none; maxBriefChars is the largest it may ask for.
	defaultBriefChars = 24_000
	maxBriefChars     = 400_000
	// maxHitContext is how many messages of context a hit preview may ask for
	// on either side.
	maxHitContext   = 20
	defaultHitChars = 2_000
)

// wikiSyncRequest is `POST /api/v1/wiki/sync`.
func wikiSyncRequest(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	work, err := state.upgradeGate.EnterUnlessDraining("wiki sync request (HTTP)")
	if err != nil {
		return nil, ApiFailureHandoff()
	}
	defer work.Release()
	backend, err := backend(state)
	if err != nil {
		return nil, err
	}
	query, err := ExtractQuery[struct {
		Native bool `json:"native,omitempty"`
		Wait   bool `json:"wait,omitempty"`
	}](r, true)
	if err != nil {
		return nil, err
	}
	if query.Wait && !query.Native {
		return nil, ApiFailureBadRequestf("wait requires native=true")
	}
	request, err := backend.WikiSyncRequest(query.Native)
	if err != nil {
		return nil, wikiInternalFailure(ctx, "session history sync failed", err)
	}
	if !query.Wait {
		return JSONResponse(http.StatusOK, request.WikiSyncStatus), nil
	}
	// Only accepting the request holds admission. Waiting, like watching,
	// must never delay daemon handoff.
	work.Release()
	waitCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	stop := context.AfterFunc(state.shutdown, cancel)
	defer stop()
	started := time.Now()
	status, err := request.WaitNative(waitCtx)
	RecordRequestWait(ctx, time.Since(started))
	if state.shutdown.Err() != nil {
		return nil, apiFailureShutdown(state)
	}
	if err != nil {
		return nil, wikiInternalFailure(ctx, "session history sync failed", err)
	}
	return JSONResponse(http.StatusOK, status), nil
}

// wikiSyncWatchQuery is the query of the sync watch. Rust:
// deny_unknown_fields.
type wikiSyncWatchQuery struct {
	Epoch string `json:"epoch"`
	After uint64 `json:"after"`
}

// wikiSyncWatch is `GET /api/v1/wiki/sync/watch`. Extractors:
// Query<WikiSyncWatchQuery>.
func wikiSyncWatch(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	query, err := ExtractQuery[wikiSyncWatchQuery](r, true)
	if err != nil {
		return nil, err
	}
	backend, err := backend(state)
	if err != nil {
		return nil, err
	}
	// This read holds no admission and cannot delay daemon replacement. The
	// shutdown wins over a result that is ready with it (a biased select).
	watchCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	stop := context.AfterFunc(state.shutdown, cancel)
	defer stop()
	status, err := backend.WikiSyncWatch(watchCtx, query.Epoch, query.After)
	if state.shutdown.Err() != nil {
		return nil, apiFailureShutdown(state)
	}
	if err != nil {
		return nil, wikiInternalFailure(ctx, "session history sync watch failed", err)
	}
	return JSONResponse(http.StatusOK, status), nil
}

// wikiSearch is `GET /api/v1/wiki/search`. Extractors: Query<WikiSearchQuery>.
func wikiSearch(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	query, err := ExtractQuery[WikiSearchQuery](r, true)
	if err != nil {
		return nil, err
	}
	backend, err := backend(state)
	if err != nil {
		return nil, err
	}
	limit := clampUsize(query.Limit, history.DefaultWikiLimit, 1, history.MaxWikiLimit)
	text := ""
	if query.Q != nil {
		text = *query.Q
	}
	recent := query.Order != nil && *query.Order == "recent"
	var tab client.WikiSearchTab
	if query.Tab != nil {
		tab = client.WikiSearchTab(*query.Tab)
		switch tab {
		case client.WikiSearchTabSuspended, client.WikiSearchTabImport, client.WikiSearchTabArchived:
		default:
			return nil, ApiFailureBadRequestf("unknown wiki search tab %q", *query.Tab)
		}
	}
	if recent && tab == "" {
		return nil, ApiFailureBadRequestf("recent order requires a search tab")
	}
	var importable []client.WikiNativeKey
	if r.Method == http.MethodPost {
		body, err := ExtractJSON[struct {
			Importable []client.WikiNativeKey `json:"importable,omitempty" serde:"default"`
		}](r, true)
		if err != nil {
			return nil, err
		}
		importable = body.Importable
		if importable == nil {
			importable = []client.WikiNativeKey{}
		}
	}
	page, err := backend.WikiSearch(ctx, text, limit, query.UserOnly != nil && *query.UserOnly, recent, tab, importable)
	if err != nil {
		return nil, wikiInternalFailure(ctx, "session history search failed", err)
	}
	// Older dashboards reject unknown fields even on a partial result.
	if !query.ArchiveError {
		page.Status.Error = ""
	}
	return JSONResponse(http.StatusOK, page), nil
}

// wikiInternalFailure keeps the explicit 500 response Rust writes for
// SessionWiki endpoints (even if err carries a typed refusal) while skipping
// the warning when the caller disconnected.
func wikiInternalFailure(ctx context.Context, prefix string, err error) *ApiFailure {
	message := fmt.Sprintf("%s: %v", prefix, err)
	if ctx != nil && ctx.Err() != nil && errors.Is(err, ctx.Err()) {
		return NewApiFailure(http.StatusInternalServerError, message)
	}
	return ApiFailureInternal(ctx, message)
}

// clampUsize is `value.unwrap_or(fallback).clamp(low, high)` on a `usize`
// query member.
func clampUsize(value *uint, fallback, low, high int) int {
	n := uint(fallback)
	if value != nil {
		n = *value
	}
	return int(min(max(n, uint(low)), uint(high)))
}

// wikiSession tells what the index knows about one session, including whether
// Mjolnir still has a record of it (`GET /api/v1/wiki/sessions/{wiki_id}`). 404
// when the index holds no session with that id. Extractors: Path<String>.
func wikiSession(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	wikiID := r.PathValue("wiki_id")
	backend, err := backend(state)
	if err != nil {
		return nil, err
	}
	info, err := backend.WikiSession(ctx, wikiID)
	if err != nil {
		return nil, ApiFailureUnavailablef("session history lookup failed: %v", err)
	}
	if info == nil {
		return nil, ApiFailureNotFoundf("no indexed session %s", wikiID)
	}
	return JSONResponse(http.StatusOK, info), nil
}

// wikiBrief is `GET /api/v1/wiki/sessions/{wiki_id}/brief`. Extractors:
// Path<String>, Query<WikiBriefQuery>.
func wikiBrief(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	wikiID := r.PathValue("wiki_id")
	query, err := ExtractQuery[WikiBriefQuery](r, true)
	if err != nil {
		return nil, err
	}
	backend, err := backend(state)
	if err != nil {
		return nil, err
	}
	maxChars := clampUsize(query.MaxChars, defaultBriefChars, 1, maxBriefChars)
	markdown, err := backend.WikiBrief(ctx, wikiID, maxChars)
	if err != nil {
		return nil, ApiFailureUnavailablef("session history briefing failed: %v", err)
	}
	if markdown == nil {
		return nil, ApiFailureNotFoundf("no indexed session %s", wikiID)
	}
	return JSONResponse(http.StatusOK, WikiBriefResponse{Markdown: *markdown}), nil
}

// wikiHits is `GET /api/v1/wiki/sessions/{wiki_id}/hits`. Extractors:
// Path<String>, Query<WikiHitsQuery>.
func wikiHits(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	wikiID := r.PathValue("wiki_id")
	query, err := ExtractQuery[WikiHitsQuery](r, true)
	if err != nil {
		return nil, err
	}
	backend, err := backend(state)
	if err != nil {
		return nil, err
	}
	contextMessages := clampUsize(query.ContextMessages, 1, 0, maxHitContext)
	perMessageChars := clampUsize(query.PerMessageChars, defaultHitChars, 1, maxBriefChars)
	transcript, err := backend.WikiHits(ctx, wikiID, query.Q, contextMessages, perMessageChars, query.UserOnly != nil && *query.UserOnly)
	if err != nil {
		return nil, ApiFailureUnavailablef("session history transcript hits failed: %v", err)
	}
	if transcript == nil {
		return nil, ApiFailureNotFoundf("no indexed session %s", wikiID)
	}
	// Clients of the daemon protocol use UTF-8 byte offsets. JavaScript
	// slices strings in UTF-16 code units.
	for _, block := range transcript.Blocks {
		bytes, units := 0, 0
		for i, hit := range block.Hits {
			for j, end := range hit {
				if end < bytes || end > len(block.Text) {
					return nil, ApiFailureUnavailablef("invalid transcript highlight")
				}
				for _, r := range block.Text[bytes:end] {
					units += utf16.RuneLen(r)
				}
				block.Hits[i][j] = units
				bytes = end
			}
		}
	}
	return JSONResponse(http.StatusOK, transcript), nil
}

// wikiRestore is `POST /api/v1/wiki/sessions/{wiki_id}/restore`. Extractors:
// Path<String>, HeaderMap, Json<WikiRestoreBody>; it answers 201 with a
// WikiRestoreResponse.
func wikiRestore(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	wikiID := r.PathValue("wiki_id")
	request, err := ExtractJSON[WikiRestoreBody](r, true)
	if err != nil {
		return nil, err
	}
	backend, err := backend(state)
	if err != nil {
		return nil, err
	}
	direct := loopbackAuthenticated(state, r.Header)
	includeRegistration := request.IncludeRegistration
	if !direct && (includeRegistration || len(request.AdditionalMounts) > 0 || request.ResourceAllocation != nil) {
		return nil, ApiFailureBadRequestf("terminal wiki restore options require the direct daemon API")
	}
	resourceAllocation := request.ResourceAllocation
	if !includeRegistration {
		view, err := currentViewerSnapshot(state)
		if err != nil {
			return nil, err
		}
		if err := requireNamedProfile(view, request.ProfileID); err != nil {
			return nil, err
		}
		// Refuse an unknown or unrunnable target here, before the daemon
		// can find or create the archived project's bundle (writing
		// bundle config) for a launch that will only fail.
		if _, err := requireLaunchableTarget(view, request.TargetID); err != nil {
			return nil, err
		}
		// An omitted allocation stays omitted: the daemon resolves the
		// default after it has identified the archived project's bundle,
		// so a bundle-configured size is not pre-empted here by the
		// target's snapshot default arriving as an explicit allocation.
	}
	// Once admitted, registration and the archived hand-off must finish
	// together even if the HTTP client disconnects.
	registered, err := runAdmittedMutation(ctx, state, "wiki restore (HTTP)", func(ctx context.Context) (*client.RegisteredSession, error) {
		workspaceID := ""
		if request.WorkspaceID != nil {
			workspaceID = *request.WorkspaceID
		}
		restored, err := backend.WikiRestore(ctx, client.WikiRestoreRequest{
			WikiID:             wikiID,
			WorkspaceID:        workspaceID,
			ProfileID:          request.ProfileID,
			TargetTemplateID:   request.TargetID,
			ProjectDirectory:   request.ProjectDirectory,
			AdditionalMounts:   request.AdditionalMounts,
			ResourceAllocation: resourceAllocation,
		})
		if err != nil {
			// Answered as a create's failure is. A handoff refusal can come
			// only from a draining admission, before the session is
			// registered (this admission keeps the gate from closing), and
			// the bundle found or created by then is found again, so the
			// client's replay restores once.
			return nil, err
		}
		if restored == nil {
			return nil, ApiFailureNotFoundf("no indexed session %s", wikiID)
		}
		// Model and effort are applied once the harness is up, as on creation.
		if err := backend.StartFollowup(ctx, restored.Session.ID, store.StartFollowup{
			Model:  request.Model,
			Effort: request.Effort,
			Prompt: nil,
		}); err != nil {
			return nil, ApiFailureFromError(ctx, err)
		}
		return restored, nil
	})
	if err != nil {
		return nil, err
	}
	response := WikiRestoreResponse{SessionID: registered.Session.ID}
	if registered.ProjectNoticeWords != nil {
		notice := registered.ProjectNoticeWords.In(requestLocalizer(ctx))
		response.Notice = &notice
	}
	if includeRegistration {
		response.Registered = registered
	}
	return JSONResponse(http.StatusCreated, response), nil
}
