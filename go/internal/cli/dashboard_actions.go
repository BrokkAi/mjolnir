// Port of mj-cli/src/dashboard/actions.rs.
//
// What the dashboard does with the work its key handling asks for.
//
// Every arm here either updates UI state directly or starts a background
// job, including SetupLogin, whose terminal connection runs in a background
// task.

package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/buildcache"
	"github.com/BrokkAi/mjolnir/go/internal/chat"
	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/daemonfeed"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"github.com/BrokkAi/mjolnir/go/internal/tui"
	"github.com/BrokkAi/mjolnir/go/internal/wiretypes"
)

// The dashboard owns the list of destinations. Each worker records its
// install answer before preview, even if quit never drains its UI update.
// A successful repair clears only that host's last completed failure.
type mbxInstallDestination struct {
	host        buildcache.CacheHost
	mu          sync.Mutex
	label       string
	inFlight    int
	lastFailure error
}

func (c *dashboardContext) beginMbxInstall(machineID string, machine core.Machine) *mbxInstallDestination {
	// MbxInstallStarted requires a preview from a persistent cache host.
	host, _ := buildcache.CacheHostForMachine(machine)
	var dest *mbxInstallDestination
	for _, d := range c.mbxInstalls {
		if host.IsLocal() != d.host.IsLocal() {
			continue
		}
		if host.IsLocal() || core.SameSshPlace(host.SSH, d.host.SSH) {
			dest = d
			break
		}
	}
	if dest == nil {
		dest = &mbxInstallDestination{host: host}
		c.mbxInstalls = append(c.mbxInstalls, dest)
	}
	var label string
	if host.IsLocal() {
		label = client.MachineLabel(machineID, machine)
	} else {
		label = host.SSH.DestinationLabel()
		if machineID != label {
			label = machineID + " (" + label + ")"
		}
	}
	dest.mu.Lock()
	dest.label = label
	dest.inFlight++
	dest.mu.Unlock()
	return dest
}

func (d *mbxInstallDestination) run(install func() (string, error)) (string, error) {
	// A panic before the answer leaves this attempt unconfirmed. The
	// dashboard task supervisor still receives and reports the panic.
	var err error = client.DeliveryUnconfirmed{}
	defer func() {
		d.mu.Lock()
		d.inFlight--
		d.lastFailure = err
		d.mu.Unlock()
	}()
	installed, err := install()
	return installed, err
}

func (d *mbxInstallDestination) exitReport() string {
	d.mu.Lock()
	label, pending, err := d.label, d.inFlight, d.lastFailure
	d.mu.Unlock()
	if pending > 0 || jobWasCancelled(err) ||
		errors.Is(err, context.DeadlineExceeded) || errors.As(err, new(client.DeliveryUnconfirmed)) {
		return l10n.F("Could not confirm the mbx installation on %s. Run Install again.", label)
	}
	if err != nil {
		return label + ": " + mbxInstallFailure(err)
	}
	return ""
}

func mbxInstallFailure(err error) string {
	return l10n.F("mbx installation interrupted — run Install again: %s", client.FailureText(err))
}

// mbxInstallCompletion is a finished mbx install with the build cache
// preview read after it. Each error is the failure text of its half (Rust's
// Result<_, String>).
type mbxInstallCompletion struct {
	install             string
	installError        *string
	preview             *core.BuildCachePreview
	previewError        *string
	installMbxAvailable bool
}

// installMbxThenPreview installs mbx, then refreshes the build cache
// preview. A failed install goes into the completion rather than failing
// the job, so the preview still runs and the dashboard shows both answers;
// each failure is logged here instead, the install as a save and the
// preview as a read.
func installMbxThenPreview(destination *mbxInstallDestination, install func() (string, error), preview func() (client.BuildCacheAvailability, error)) mbxInstallCompletion {
	var completion mbxInstallCompletion
	installed, err := destination.run(install)
	if err != nil {
		logJobFailure(l10n.T("installing mbx"), jobSaves, err)
		failure := mbxInstallFailure(err)
		completion.installError = &failure
	} else {
		completion.install = installed
	}
	availability, err := preview()
	if err != nil {
		logJobFailure(l10n.T("previewing the build cache"), jobReads, err)
		failure := client.FailureText(err)
		completion.previewError = &failure
	} else {
		completion.preview = availability.First
		completion.installMbxAvailable = availability.Second
	}
	return completion
}

// chatToggle is a chat-scoped toggle the host's keys can run.
type chatToggle uint8

const (
	chatToggleTranscriptRendering chatToggle = iota
	chatToggleDictation
)

// applyChatToggle applies a toggle to the conversation on screen, or says
// there is none.
//
// The keys that run these live in the dashboard's command registry, so they
// answer from every surface, including a pane that has never opened a chat.
func applyChatToggle(dashboard *tui.DashboardState, activeChat *chat.ActiveChat, toggle chatToggle) {
	if activeChat == nil {
		dashboard.SetNotice(l10n.T("No conversation is open."))
		return
	}
	switch toggle {
	case chatToggleTranscriptRendering:
		activeChat.ToggleTranscriptRendering()
	case chatToggleDictation:
		if reason, refused := activeChat.ToggleDictation(); refused {
			dashboard.SetNotice(reason)
		}
	}
}

// copiedSessionIDNotice is what the notice bar says after the session
// menu's Copy session ID. The clipboard gets the full ID; the notice names
// the short form the rest of the dashboard uses.
func copiedSessionIDNotice(sessionID string) string {
	return l10n.F("Copied session ID %s", core.ShortID(sessionID))
}

func copiedVerificationLinkNotice() string {
	return l10n.T("Copied the verification link. Open it in a browser signed in to that account, then refresh quotas.")
}

// actionDaemonRequest runs request against the daemon client connect
// returns and closes it afterwards, as a Rust statement that connects and
// awaits one call on the temporary does.
func actionDaemonRequest[T any](
	ctx context.Context,
	connect func(context.Context) (*client.DaemonClient, error),
	request func(*client.DaemonClient) (T, error),
) (T, error) {
	daemonClient, err := connect(ctx)
	if err != nil {
		var zero T
		return zero, err
	}
	defer daemonClient.Close()
	return request(daemonClient)
}

// actionHTTPRequest is actionDaemonRequest over the connected daemon's HTTP
// client (`connect().await?.http().await?`).
func actionHTTPRequest[T any](
	ctx context.Context,
	connect func(context.Context) (*client.DaemonClient, error),
	request func(*client.HttpDaemonClient) (T, error),
) (T, error) {
	return actionDaemonRequest(ctx, connect, func(daemonClient *client.DaemonClient) (T, error) {
		api, err := daemonClient.HTTP(ctx)
		if err != nil {
			var zero T
			return zero, err
		}
		return request(api)
	})
}

// awaitSessionLifecycle connects, submits request through the admission and
// waits for the daemon to finish it, which is what every lifecycle arm's
// worker does.
func awaitSessionLifecycle(admission lifecycleSubmission, request client.SessionLifecycleRequest) (client.LifecycleCompletion, error) {
	ctx := context.Background()
	return actionDaemonRequest(ctx, ConnectOrStart, func(daemonClient *client.DaemonClient) (client.LifecycleCompletion, error) {
		receipt, err := admission.submit(ctx, daemonClient, request)
		if err != nil {
			return nil, err
		}
		return daemonClient.WaitSessionLifecycle(ctx, receipt)
	})
}

func startSuspension(c *dashboardContext, sessionID string, consent core.SuspendConsent) {
	name := c.sessionNoticeLabel(sessionID)
	notice := c.dashboard.SetNotice(l10n.F("Suspending %s…", name), name)
	request := c.beginLifecycleOperation(sessionID, tui.SessionOperationKindSuspending)
	if operation := c.lifecycleOperations[sessionID]; operation != nil {
		kept := consent
		operation.suspendConsent = &kept
		operation.notice = notice
	}
	spawnLifecycleOperation(request, c.criticalOperations, func(_ *atomic.Bool, admission lifecycleSubmission) (daemonfeed.LifecycleSuccess, error) {
		if _, err := awaitSessionLifecycle(admission, client.SessionLifecycleRequestSuspend{
			SessionID:           sessionID,
			Interrupt:           consent.Interrupt,
			DiscardUntracked:    consent.DiscardUntracked,
			AbortOperations:     consent.AbortOperations,
			WithoutCheckpoint:   consent.WithoutCheckpoint,
			ConfirmNoCheckpoint: consent.ConfirmNoCheckpoint,
			HistoryOnly:         consent.HistoryOnly,
		}); err != nil {
			return nil, err
		}
		return daemonfeed.LifecycleSuccessClosed{}, nil
	})
}

// applyDashboardAction carries out one dashboard action.
func applyDashboardAction(ctx context.Context, c *dashboardContext, action tui.DashboardAction) error {
	c.cancelStalePathInput()
	// A fast-start launch bypasses the new-session key, so it meets the Git
	// identity check here.
	if launch, ok := action.(tui.DashboardActionGoLaunch); ok {
		action = c.dashboard.GateLaunchOnGitIdentity(launch)
	}
	switch action := action.(type) {
	case tui.DashboardActionSetOperatorAway:
		away := action.Away
		revision := c.dashboard.OperatorPresenceRevision()
		spawnCriticalAsync(c.criticalOperations, l10n.T("changing operator presence"), c.dashboardIoTx, 30*time.Second,
			func(ctx context.Context) (struct{}, error) {
				return actionHTTPRequest(ctx, ConnectOrStart, func(api *client.HttpDaemonClient) (struct{}, error) {
					return struct{}{}, api.SetOperatorAway(ctx, away)
				})
			},
			func(_ struct{}, err error) dashboardIoUpdate {
				return dashboardIoUpdateOperatorAway{away: away, revision: revision, err: err}
			})
	case tui.DashboardActionNone:
	case tui.DashboardActionCheckGitIdentity:
		// The daemon reads Git in the environment its sessions inherit.
		updates := c.dashboardIoTx
		core.Spawn(func() struct{} {
			ctx := context.Background()
			identity, err := actionHTTPRequest(ctx, ConnectOrStart, func(api *client.HttpDaemonClient) (client.GitIdentity, error) {
				return api.GitIdentity(ctx)
			})
			report(updates, dashboardIoUpdate(dashboardIoUpdateGitIdentityChecked{identity: identity, err: err}))
			return struct{}{}
		})
	case tui.DashboardActionSaveGitIdentity:
		name, email := action.Name, action.Email
		spawnCriticalAsync(c.criticalOperations, l10n.T("saving the Git identity"), c.dashboardIoTx, saveAckTimeout,
			func(ctx context.Context) (client.GitIdentity, error) {
				return actionHTTPRequest(ctx, ConnectOrStart, func(api *client.HttpDaemonClient) (client.GitIdentity, error) {
					return api.SetGitIdentity(ctx, name, email)
				})
			},
			func(identity client.GitIdentity, err error) dashboardIoUpdate {
				return dashboardIoUpdateGitIdentitySaved{identity: identity, err: err}
			})
	case tui.DashboardActionCopyNativeSessionId:
		if err := c.copyText(action.NativeSessionID, l10n.T("Copied session ID")); err != nil {
			return err
		}
	case tui.DashboardActionCopySessionId:
		if err := c.copyText(action.SessionID, copiedSessionIDNotice(action.SessionID)); err != nil {
			return err
		}
	case tui.DashboardActionVerifyAccount:
		c.openOrCopy(action.URL, "open the account verification page", copiedVerificationLinkNotice(), l10n.T("Opening the verification page in the browser. Refresh quotas when you have verified the account."))
	case tui.DashboardActionToggleTranscriptRendering:
		dashboard, visible := c.dashboardAndVisibleChat()
		applyChatToggle(dashboard, visible, chatToggleTranscriptRendering)
	case tui.DashboardActionToggleDictation:
		dashboard, visible := c.dashboardAndVisibleChat()
		applyChatToggle(dashboard, visible, chatToggleDictation)
	case tui.DashboardActionGoLaunch:
		// The launch carries the workspace and folder it began in.
		launch := action
		c.cancelStartupSession()
		c.dashboard.SetNotice(l10n.T("Preparing session…"))
		config := c.controller.Config
		// Logged as a read: a failure is mostly the saved setup no longer
		// matching the configuration, and the launch it prepares is the
		// user's to repeat.
		spawnCriticalIO(jobReads, c.criticalOperations, l10n.T("preparing fast-start session"), c.dashboardIoTx,
			func() (core.GoRecipe, error) { return resolveGoRecipe(&config, launch.Directory, launch.Recipe) },
			func(resolved core.GoRecipe, err error) dashboardIoUpdate {
				return dashboardIoUpdateGoPrepared{launch: launch, recipe: resolved, err: err}
			})
	case tui.DashboardActionSaveSpinnerStyle:
		spawnSpinnerStyleSave(action.Style, c.dashboardIoTx, c.criticalOperations)
	case tui.DashboardActionQuitDetach:
		c.requestShutdown()
	case tui.DashboardActionSelectWorkspace:
		// An explicit choice outranks opening a workspace created earlier.
		c.pendingWorkspaceSelection = nil
		if active, ok := c.dashboard.ActiveWorkspaceID(); !ok || active != action.WorkspaceID {
			workspaceID := action.WorkspaceID
			c.selectWorkspace(&workspaceID)
		}
	case tui.DashboardActionLoadNativeAgentHistory:
		updates := c.dashboardIoTx
		owner, child, before := action.Owner, action.Child, action.Before
		core.Spawn(func() struct{} {
			ctx := context.Background()
			page, err := actionHTTPRequest(ctx, ConnectOrStart, func(api *client.HttpDaemonClient) (core.NativeAgentHistoryPage, error) {
				return api.NativeAgentHistory(ctx, owner, child, before)
			})
			report(updates, dashboardIoUpdate(dashboardIoUpdateNativeAgentHistory{owner: owner, child: child, page: page, err: err}))
			return struct{}{}
		})
	case tui.DashboardActionStopNativeAgent:
		updates := c.dashboardIoTx
		owner, child := action.Owner, action.Child
		core.Spawn(func() struct{} {
			ctx := context.Background()
			_, err := actionHTTPRequest(ctx, client.ConnectExisting, func(api *client.HttpDaemonClient) (struct{}, error) {
				return struct{}{}, api.StopBackgroundTask(ctx, owner, "native-agent:"+child)
			})
			report(updates, dashboardIoUpdate(dashboardIoUpdateNativeAgentStopped{owner: owner, child: child, err: err}))
			return struct{}{}
		})
	case tui.DashboardActionOpenSubagents:
		c.openSubagents(action.ParentID)
	case tui.DashboardActionDismissNotification:
		spawnNotificationDismissal(c, action)
		if action.OpenSession != nil {
			return applyDashboardAction(ctx, c, action.OpenSession)
		}
	case tui.DashboardActionPriorityAction:
		spawnPriorityAction(c, action)
		if action.OpenSession != nil {
			return applyDashboardAction(ctx, c, action.OpenSession)
		}
	case tui.DashboardActionInterruptAll:
		updates := c.dashboardIoTx
		sessionID := action.SessionID
		core.Spawn(func() struct{} {
			ctx := context.Background()
			result, err := actionHTTPRequest(ctx, client.ConnectExisting, func(api *client.HttpDaemonClient) (client.InterruptAllResult, error) {
				return api.InterruptAll(ctx, sessionID)
			})
			report(updates, dashboardIoUpdate(dashboardIoUpdateInterruptAllFinished{result: result, err: err}))
			return struct{}{}
		})
	case tui.DashboardActionInterruptTurn:
		// The chat is what knows the turn and sends the interrupt, so the
		// command reaches only a conversation this terminal has open.
		var notice string
		if open := c.chats[action.SessionID]; open == nil {
			notice = l10n.T("Open the conversation to interrupt its turn.")
		} else if !open.InterruptTurn() {
			notice = l10n.T("No turn to interrupt.")
		}
		if notice != "" {
			c.dashboard.SetNotice(notice)
		}
	case tui.DashboardActionExitSubagentWorkspace:
		parentID, hasParent := c.dashboard.SubagentParentID()
		c.dashboard.CloseSubagentWorkspace()
		if hasParent {
			c.openChatSession(parentID)
		}
	case tui.DashboardActionLoadWorkspaceManagement:
		spawnWorkspaceManagementLoad(action.Generation, c.dashboardIoTx)
	case tui.DashboardActionCreateWorkspace:
		spawnWorkspaceCreate(action.Generation, action.Name, c.dashboardIoTx, c.criticalOperations)
	case tui.DashboardActionRenameWorkspace:
		spawnWorkspaceRename(action.Generation, action.WorkspaceID, action.Name, c.dashboardIoTx, c.criticalOperations)
	case tui.DashboardActionCloseWorkspace:
		spawnWorkspaceClose(action.Generation, action.WorkspaceID, c.dashboardIoTx, c.criticalOperations)
	case tui.DashboardActionRecoverWorkspaceDraft:
		var failure *string
		if action.SessionID != nil {
			failure = c.workspaceDraftRecoveryError(*action.SessionID)
		}
		if failure != nil {
			c.dashboard.FinishWorkspaceManagement(action.Generation, nil, errors.New(*failure), false)
		} else {
			spawnWorkspaceDraftRecovery(action.Generation, action.DraftID, c.dashboardIoTx)
		}
	case tui.DashboardActionDiscardWorkspaceDrafts:
		spawnWorkspaceDraftDiscard(action.Generation, action.WorkspaceID, action.DraftID, c.dashboardIoTx, c.criticalOperations)
	case tui.DashboardActionOpenConfig:
		c.dashboard.BeginSetup()
	case tui.DashboardActionDiscoverSetup:
		spawnSetupDiscovery(action.Generation, action.Scope, action.Machines, c.dashboardIoTx, c.criticalOperations)
	case tui.DashboardActionCheckAvailability:
		spawnAvailabilityCheck(c.dashboardIoTx)
	case tui.DashboardActionLoadContainerHistory:
		c.spawnStoredMetadataRead("load remembered directories", func(read storedMetadataRead) dashboardIoUpdate {
			return dashboardIoUpdateContainerHistory{loadID: action.LoadID, read: read}
		})
	case tui.DashboardActionResolveContainerPath:
		inputContext := c.dashboard.PathInputContext()
		targetID, source := action.TargetTemplateID, action.Source
		cancelled, _ := spawnCancellableIOWithToken(jobReads, c.criticalOperations, l10n.T("resolving attached directory"), c.dashboardIoTx,
			func(cancelled *atomic.Bool) (string, error) {
				return machineRequest(cancelled, func(ctx context.Context, api *client.HttpDaemonClient) (string, error) {
					return api.ResolveContainerPath(ctx, targetID, source)
				})
			},
			func(path string, err error) dashboardIoUpdate {
				return dashboardIoUpdateContainerPathResolved{context: inputContext, path: path, err: err}
			})
		c.trackPathInput(cancelled)
	case tui.DashboardActionResolveSetupPath:
		generation, draft, path, value, machine := action.Generation, action.Draft, action.Path, action.Value, action.Machine
		requested := value
		cancelled, _ := spawnCancellableIOWithToken(jobReads, c.criticalOperations, l10n.T("resolving setup path"), c.dashboardIoTx,
			func(cancelled *atomic.Bool) (string, error) {
				return machineRequest(cancelled, func(ctx context.Context, api *client.HttpDaemonClient) (string, error) {
					return api.ResolveSetupPath(ctx, machine, requested)
				})
			},
			func(resolved string, err error) dashboardIoUpdate {
				return dashboardIoUpdateSetupPathResolved{generation: generation, draft: draft, path: path, value: value, resolved: resolved, err: err}
			})
		c.trackPathInput(cancelled)
	case tui.DashboardActionPreviewBuildCache:
		// A stale answer is dropped by its key, so the job is not tied to
		// the path-input job that a later edit would cancel.
		generation, key, machine := action.Generation, action.Key, action.Machine
		spawnCancellableIOWithToken(jobReads, c.criticalOperations, l10n.T("previewing the build cache"), c.dashboardIoTx,
			func(cancelled *atomic.Bool) (client.BuildCacheAvailability, error) {
				return machineRequest(cancelled, func(ctx context.Context, api *client.HttpDaemonClient) (client.BuildCacheAvailability, error) {
					return api.PreviewBuildCache(ctx, machine)
				})
			},
			func(availability client.BuildCacheAvailability, err error) dashboardIoUpdate {
				if err != nil {
					return dashboardIoUpdateBuildCachePreviewed{generation: generation, key: key, err: err, installMbxAvailable: false}
				}
				return dashboardIoUpdateBuildCachePreviewed{
					generation:          generation,
					key:                 key,
					preview:             availability.First,
					installMbxAvailable: availability.Second,
				}
			})
	case tui.DashboardActionInstallMbx:
		if !c.dashboard.MbxInstallStarted(action.Generation, action.Key, action.MachineID) {
			return nil
		}
		generation, key, machineID, machine := action.Generation, action.Key, action.MachineID, action.Machine
		destination := c.beginMbxInstall(machineID, machine)
		spawnCancellableIOWithToken(jobSaves, c.criticalOperations, l10n.T("installing mbx"), c.dashboardIoTx,
			func(cancelled *atomic.Bool) (mbxInstallCompletion, error) {
				return installMbxThenPreview(destination,
					func() (string, error) {
						return machineRequest(cancelled, func(ctx context.Context, api *client.HttpDaemonClient) (string, error) {
							return api.InstallMbx(ctx, machine)
						})
					},
					func() (client.BuildCacheAvailability, error) {
						return machineRequest(cancelled, func(ctx context.Context, api *client.HttpDaemonClient) (client.BuildCacheAvailability, error) {
							return api.PreviewBuildCache(ctx, machine)
						})
					},
				), nil
			},
			func(completion mbxInstallCompletion, err error) dashboardIoUpdate {
				if err != nil {
					failure := err.Error()
					skipped := l10n.T("preview refresh was skipped because the background task failed")
					completion = mbxInstallCompletion{installError: &failure, previewError: &skipped}
				}
				update := dashboardIoUpdateMbxInstalled{
					generation:          generation,
					key:                 key,
					machineID:           machineID,
					installed:           completion.install,
					preview:             completion.preview,
					installMbxAvailable: completion.installMbxAvailable,
				}
				if completion.installError != nil {
					update.err = errors.New(*completion.installError)
				}
				if completion.previewError != nil {
					update.previewErr = errors.New(*completion.previewError)
				}
				return update
			})
	case tui.DashboardActionPreviewArchiveSpace:
		// Walks the sessions directory, so it belongs in the blocking pool; a
		// stale answer is dropped by its days value.
		generation, olderThanDays := action.Generation, action.OlderThanDays
		spawnIO("estimating archive space", c.dashboardIoTx,
			func() (core.ArchiveSpacePreview, error) {
				ctx := context.Background()
				return actionDaemonRequest(ctx, ConnectOrStart, func(daemonClient *client.DaemonClient) (core.ArchiveSpacePreview, error) {
					return daemonClient.ArchiveSpacePreview(ctx, olderThanDays)
				})
			},
			func(preview core.ArchiveSpacePreview, err error) dashboardIoUpdate {
				return dashboardIoUpdateArchiveSpacePreviewed{generation: generation, olderThanDays: olderThanDays, preview: preview, err: err}
			})
	case tui.DashboardActionSaveSetup:
		spawnSetupSave(action.Generation, action.Original, action.Updated, action.Secrets, nil, c.dashboardIoTx, c.criticalOperations)
	case tui.DashboardActionSaveSetupAndLogin:
		profileID := action.ProfileID
		spawnSetupSave(action.Generation, action.Original, action.Updated, action.Secrets, &profileID, c.dashboardIoTx, c.criticalOperations)
	case tui.DashboardActionOpenManagedSetup:
		c.dashboard.BeginManagedSetup()
	case tui.DashboardActionSetupLogin:
		login, err := startActiveLogin(action.ProfileID, action.Generation)
		if err != nil {
			c.dashboard.SetupLoginFinished(action.Generation, action.ProfileID, tui.SetupLoginOutcomeFailed{Value: err.Error()})
		} else {
			c.login = login
		}
	// One key refreshes both panes, so it runs both requests rather than
	// leaving the user to focus each pane in turn.
	case tui.DashboardActionRefreshAll:
		// Revisit unanswered archive paths even when the dialog's rows did not
		// change.
		c.checkpointArchiveRecords.Clear()
		c.controllerChanged = true
		c.pressQuotaRefresh()
		spawnCapacityRefreshRequest(c.dashboardIoTx)
		c.quotaRefresh = c.dashboard.SetNotice(l10n.T(quotaRefreshNotice))
	case tui.DashboardActionLoadWebAccess, tui.DashboardActionRecoverWebViewer, tui.DashboardActionInspectWebListener:
		spawnWebRequest(c, action)
	case tui.DashboardActionRestartDaemon:
		spawnDaemonRestart(c)
	case tui.DashboardActionDraftProfileCapabilities:
		encoded, generation := action.Config, action.Generation
		spawnBoundedRead("starting profile capability hydration", c.dashboardIoTx, 30*time.Second,
			func(ctx context.Context) (client.DraftProfileCapabilitiesResponse, error) {
				return actionHTTPRequest(ctx, client.ConnectExisting, func(api *client.HttpDaemonClient) (client.DraftProfileCapabilitiesResponse, error) {
					return api.DraftProfileCapabilities(ctx, json.RawMessage(encoded))
				})
			},
			func(response client.DraftProfileCapabilitiesResponse, err error) dashboardIoUpdate {
				return dashboardIoUpdateProfileHydration{generation: generation, keys: response.Keys, err: err}
			})
	case tui.DashboardActionSelectProviderProfile:
		request, generation := action.Request, action.Generation
		spawnAsyncIO("selecting provider profile", c.dashboardIoTx,
			func(ctx context.Context) (string, error) {
				return actionHTTPRequest(ctx, client.ConnectExisting, func(api *client.HttpDaemonClient) (string, error) {
					return api.SelectProviderProfile(ctx, request)
				})
			},
			func(profileID string, err error) dashboardIoUpdate {
				return dashboardIoUpdateProviderProfileSelection{generation: generation, profileID: profileID, err: err}
			})
	case tui.DashboardActionProbeGitStatus:
		c.spawnGitProbe(action.SessionID)
	case tui.DashboardActionCancelWebAccess:
		if c.webRequestCancel != nil {
			c.webRequestCancel()
		}
		c.webRequestCancel = nil
		c.webRequestGeneration++
	case tui.DashboardActionLoadMountHistory, tui.DashboardActionRefreshProjects:
		retry := false
		if refresh, ok := action.(tui.DashboardActionRefreshProjects); ok {
			retry = refresh.Retry
		}
		progress := progressNotice{c.dashboard.SetNotice(l10n.T("Refreshing recent projects…"))}
		historyTx := c.dashboardIoTx
		var pickerContext *string
		if picker, ok := c.dashboard.ProjectCatalogContext(); ok {
			pickerContext = &picker
		}
		historyContext := pickerContext
		spawnBoundedRead("refreshing projects", c.dashboardIoTx, 125*time.Second,
			func(ctx context.Context) (core.ProjectCatalogView, error) {
				metadata, err := storedSessionMetadata(ctx)
				// A failed read ends the refresh: spawnBoundedRead logs the
				// failure once, and the picker reports it (#3356).
				if err != nil {
					return core.ProjectCatalogView{}, err
				}
				// Publish the history before requesting discovery. A late
				// history snapshot cannot erase locations discovery adds.
				report(historyTx, dashboardIoUpdate(dashboardIoUpdateMountHistory{context: historyContext, metadata: metadata}))
				return actionHTTPRequest(ctx, ConnectOrStart, func(api *client.HttpDaemonClient) (core.ProjectCatalogView, error) {
					view, err := api.ProjectCatalog(ctx, true, retry)
					if err != nil {
						return core.ProjectCatalogView{}, err
					}
					for view.Status.State == core.ProjectCatalogStateRefreshing {
						select {
						case <-ctx.Done():
							return core.ProjectCatalogView{}, ctx.Err()
						case <-time.After(250 * time.Millisecond):
						}
						view, err = api.ProjectCatalog(ctx, false, false)
						if err != nil {
							return core.ProjectCatalogView{}, err
						}
					}
					return view, nil
				})
			},
			func(view core.ProjectCatalogView, err error) dashboardIoUpdate {
				return dashboardIoUpdateProjectCatalog{progressNotice: progress, context: pickerContext, catalog: view, err: err}
			})
	case tui.DashboardActionCheckProjectDirectories:
		for _, path := range action.Paths {
			reported := path
			label := l10n.F("checking project directory %s", path)
			spawnCancellableIO(jobReads, c.criticalOperations, label, c.dashboardIoTx,
				func(cancelled *atomic.Bool) (*bool, error) {
					checked, err := machineRequest(cancelled, func(ctx context.Context, api *client.HttpDaemonClient) ([]wiretypes.DaemonPair[string, bool], error) {
						return api.CheckProjectDirectories(ctx, []string{path})
					})
					if err != nil || len(checked) == 0 {
						return nil, err
					}
					exists := checked[0].Second
					return &exists, nil
				},
				func(exists *bool, err error) dashboardIoUpdate {
					if err != nil {
						exists = nil
					}
					return dashboardIoUpdateProjectDirectory{path: reported, exists: exists}
				})
		}
	case tui.DashboardActionTestTarget:
		// A new run replaces the handle, so stop any earlier run first.
		if previous := c.targetTestCancel; previous != nil {
			previous.cancelled.Store(true)
		}
		targetID := action.TargetID
		cancelled, _ := spawnCancellableIOWithToken(jobReads, c.criticalOperations, l10n.F("testing target %s", targetID), c.dashboardIoTx,
			func(cancelled *atomic.Bool) (client.TargetTestResult, error) {
				return machineRequest(cancelled, func(ctx context.Context, api *client.HttpDaemonClient) (client.TargetTestResult, error) {
					return api.TestTarget(ctx, targetID)
				})
			},
			func(result client.TargetTestResult, err error) dashboardIoUpdate {
				return dashboardIoUpdateTargetTest{run: action.Run, warnings: result.Warnings, err: err}
			})
		c.targetTestCancel = &targetTestHandle{run: action.Run, cancelled: cancelled}
	case tui.DashboardActionCancelTargetTest:
		if handle := c.targetTestCancel; handle != nil && handle.run == action.Run {
			c.targetTestCancel = nil
			handle.cancelled.Store(true)
		}
	case tui.DashboardActionRenameProfile:
		spawnConfigRename(configRenameRequest{
			what:    l10n.F("profile %s to %s", action.OldID, action.NewID),
			oldID:   action.OldID,
			newID:   action.NewID,
			profile: true,
		}, c.dashboardIoTx, c.criticalOperations)
	case tui.DashboardActionRenameTarget:
		spawnConfigRename(configRenameRequest{
			what:    l10n.F("target %s to %s", action.OldID, action.NewID),
			oldID:   action.OldID,
			newID:   action.NewID,
			profile: false,
		}, c.dashboardIoTx, c.criticalOperations)
	case tui.DashboardActionPasteFromClipboard:
		if !c.clipboardReadInFlight {
			c.clipboardReadInFlight = true
			progress := progressNotice{c.dashboard.SetNotice(l10n.T("Reading clipboard…"))}
			spawnClipboardRead(c.readClipboard, progress, c.dashboard.PasteTarget(), c.dashboardIoTx)
		}
	case tui.DashboardActionMarkAllRead:
		receipts := make([]sessionThrough, 0, len(action.Receipts))
		for _, receipt := range action.Receipts {
			receipts = append(receipts, sessionThrough{sessionID: receipt.First, through: receipt.Second})
		}
		c.acknowledgeDashboardSessions(receipts)
	case tui.DashboardActionOpenResumeDialog:
		c.startResumeDiscovery()
	case tui.DashboardActionOpenFilteredResumeDialog:
		c.startResumeDiscoveryWithFilter(&resumeDiscoveryFilter{query: action.Query, state: action.State})
	case tui.DashboardActionSearchArchivedSessions:
		if previous := c.wikiSearchTask; previous != nil {
			c.wikiSearchTask = nil
			previous.cancel()
		}
		cancel := spawnWikiSearch(action.RequestID, action.Query, action.UserOnly, action.MostRecent, action.Tab, c.dashboard.ResumeImportable(), wikiSearchDebounce, c.dashboardIoTx)
		c.wikiSearchTask = &generationTask{generation: action.RequestID, cancel: cancel}
	case tui.DashboardActionLoadResumeRecord:
		spawnResumeRecord(action.SessionID, c.dashboardIoTx)
	case tui.DashboardActionLoadArchivedBrief:
		spawnWikiBrief(action.WikiID, c.dashboardIoTx)
	case tui.DashboardActionLoadArchivedHits:
		spawnWikiHits(action.WikiID, action.Query, action.UserOnly, c.dashboardIoTx)
	case tui.DashboardActionRestoreArchivedSession:
		startArchiveRestore(c, action)
	case tui.DashboardActionImportSession:
		if _, ok := c.dashboard.ActiveWorkspaceID(); !ok {
			c.dashboard.SetNotice(l10n.T("Select a workspace before importing a session."))
		} else {
			c.startImport(pendingDashboardImport{
				profileID:       action.ProfileID,
				nativeSessionID: action.NativeSessionID,
				displayTitle:    action.DisplayTitle,
			}, dashboardImportSafety{projectRoot: nil, createManagedWorktree: nil, accepted: false})
		}
	case tui.DashboardActionCancelImport:
		if active := c.activeImport; active != nil {
			active.cancelled.Store(true)
			c.dashboard.UpdateImportProgress(1, nil, l10n.T("Cancelling upload…"))
		}
	case tui.DashboardActionConfirmImportBundle:
		pending := c.pendingImport
		c.pendingImport = nil
		if pending == nil {
			c.dashboard.FinishImport()
			c.dashboard.SetNotice(l10n.T("Import confirmation expired."))
			return nil
		}
		if action.Accepted {
			if _, ok := c.dashboard.ActiveWorkspaceID(); !ok {
				c.dashboard.FinishImport()
				c.dashboard.SetNotice(l10n.T("Select a workspace before importing a session."))
			} else {
				projectRoot := action.ProjectRoot
				c.startImport(*pending, dashboardImportSafety{
					createManagedWorktree: action.CreateManagedWorktree,
					projectRoot:           &projectRoot,
					accepted:              true,
				})
			}
		} else {
			c.dashboard.FinishImport()
			c.dashboard.SetNotice(l10n.T("Import cancelled; no Mjolnir files were changed."))
		}
	case tui.DashboardActionNotificationReply:
		c.startupPrompts.enqueue(
			namedSession{name: c.sessionNoticeLabel(action.Card.SessionID), id: action.SessionID},
			action.Prompt,
			nil,
			c.dashboardIoTx,
			c.criticalOperations,
		)
	case tui.DashboardActionQueueStartupPrompt:
		// The daemon clears the saved draft only when it still holds the text
		// this prompt was typed from; anything else stays put.
		var inheritedDraft *string
		if session, ok := c.controller.State.Sessions.Get(action.SessionID); ok && session.DraftInput == action.Prompt.Payload.EncodeDraft() {
			draft := session.DraftInput
			inheritedDraft = &draft
		}
		c.startupPrompts.enqueue(
			namedSession{name: c.sessionNoticeLabel(action.SessionID), id: action.SessionID},
			action.Prompt,
			inheritedDraft,
			c.dashboardIoTx,
			c.criticalOperations,
		)
	case tui.DashboardActionWithdrawStartupPrompt:
		c.startupPrompts.withdraw(
			namedSession{name: c.sessionNoticeLabel(action.SessionID), id: action.SessionID},
			action.Prompt,
			c.dashboard,
			c.chats,
			c.dashboardIoTx,
			c.criticalOperations,
		)
	case tui.DashboardActionRenameSession:
		c.dashboard.SetNotice(l10n.T("Renaming session…"))
		sessionName := c.sessionNoticeLabel(action.SessionID)
		spawnDashboardRename(action.SessionID, sessionName, action.Title, c.dashboardIoTx, c.criticalOperations)
	case tui.DashboardActionSetSessionNotificationsIgnored:
		sessionName := c.sessionNoticeLabel(action.SessionID)
		spawnDashboardNotificationsIgnored(action.SessionID, sessionName, action.NotificationIgnoreChange, c.dashboardIoTx, c.criticalOperations)
	case tui.DashboardActionSetQuotaPreferredProfile:
		spawnQuotaPreferredSave(action.ProfileID, action.Preferred, c.dashboardIoTx, c.criticalOperations)
	case tui.DashboardActionProbeQuotaProfile:
		c.pressQuotaProbe(action.ProfileID, progressNotice{c.dashboard.SetNotice(l10n.F("Refreshing %s's quota…", action.ProfileID))})
	case tui.DashboardActionChangeWorkspace:
		c.dashboard.SetNotice(l10n.T("Moving session…"))
		sessionName := c.sessionNoticeLabel(action.SessionID)
		spawnDashboardChangeWorkspace(action.SessionID, sessionName, action.WorkspaceID, action.WorkspaceName, c.dashboardIoTx, c.criticalOperations)
	case tui.DashboardActionSaveContainerSettings:
		progress := progressNotice{c.dashboard.SetNotice(l10n.T("Saving container size and mounts…"))}
		sessionName := c.sessionNoticeLabel(action.SessionID)
		// A nil allocation is Rust's None, which the request keeps as a nil
		// pointer rather than a pointer to a nil allocation.
		var resourceAllocation *core.SessionResourceAllocation
		if action.ResourceAllocation != nil {
			allocation := action.ResourceAllocation
			resourceAllocation = &allocation
		}
		spawnDashboardContainerSettings(progress, containerSettingsRequest{
			saveID:                action.SaveID,
			sessionID:             action.SessionID,
			resourceAllocation:    resourceAllocation,
			additionalMounts:      action.AdditionalMounts,
			forgottenMountSources: action.ForgottenMountSources,
		}, sessionName, c.dashboardIoTx, c.criticalOperations)
	case tui.DashboardActionDiscoverProjects:
		job := &pathInputJob{draft: action.Context}
		request := action.Request
		job.cancelled = spawnCancellableHTTP(c.criticalOperations, l10n.T("finding projects"), c.dashboardIoTx,
			func(ctx context.Context) (core.ProjectDiscovery, error) {
				return actionHTTPRequest(ctx, ConnectOrStart, func(api *client.HttpDaemonClient) (core.ProjectDiscovery, error) {
					return api.DiscoverProjects(ctx, request)
				})
			},
			func(discovery core.ProjectDiscovery, err error) dashboardIoUpdate {
				return dashboardIoUpdateProjectDiscovery{job: job, discovery: discovery, err: err}
			})
		c.trackDiscovery(job)
	case tui.DashboardActionCompletePath:
		job := &pathInputJob{draft: c.dashboard.PathInputContext()}
		host, kind, prefix := action.Host, action.Kind, action.Prefix
		prefixForWork := prefix
		job.cancelled = spawnCancellableHTTP(c.criticalOperations, l10n.T("completing path"), c.dashboardIoTx,
			func(ctx context.Context) (core.PathCompletion, error) {
				return actionHTTPRequest(ctx, ConnectOrStart, func(api *client.HttpDaemonClient) (core.PathCompletion, error) {
					return api.CompletePath(ctx, host, prefixForWork, kind)
				})
			},
			func(completion core.PathCompletion, err error) dashboardIoUpdate {
				return dashboardIoUpdatePathCompletions{job: job, prefix: prefix, completion: completion, err: err}
			})
		c.completions.track(job)
	case tui.DashboardActionValidateMountSource:
		inputContext := c.dashboard.PathInputContext()
		progress := progressNotice{c.dashboard.SetNotice(l10n.T("Checking attached directory…"))}
		targetID, source := action.TargetTemplateID, action.Source
		requested := source
		cancelled, _ := spawnCancellableIOWithToken(jobReads, c.criticalOperations, l10n.T("validating attached directory"), c.dashboardIoTx,
			func(cancelled *atomic.Bool) (client.MountValidation, error) {
				return machineRequest(cancelled, func(ctx context.Context, api *client.HttpDaemonClient) (client.MountValidation, error) {
					return api.ValidateMountSource(ctx, targetID, requested)
				})
			},
			func(validation client.MountValidation, err error) dashboardIoUpdate {
				return dashboardIoUpdateMountValidation{progressNotice: progress, context: inputContext, source: source, resolved: validation.First, forced: validation.Second, err: err}
			})
		c.trackPathInput(cancelled)
	case tui.DashboardActionValidateSessionMounts:
		progress := progressNotice{c.dashboard.SetNotice(l10n.T("Checking attached directories…"))}
		generation := c.dashboard.SessionPreflightGeneration()
		targetID, mounts, launch := action.TargetTemplateID, action.Mounts, action.Launch
		spawnCancellableIO(jobReads, c.criticalOperations, l10n.T("validating session directories"), c.dashboardIoTx,
			func(cancelled *atomic.Bool) (client.SessionMountValidation, error) {
				return machineRequest(cancelled, func(ctx context.Context, api *client.HttpDaemonClient) (client.SessionMountValidation, error) {
					return api.ValidateSessionMounts(ctx, targetID, mounts)
				})
			},
			func(failure client.SessionMountValidation, err error) dashboardIoUpdate {
				return dashboardIoUpdateSessionMountValidation{progressNotice: progress, generation: generation, launch: launch, failure: failure, err: err}
			})
	case tui.DashboardActionPreflightResumeRepositories:
		return startResumeRepositoryPreflight(c, action.Launch)
	case tui.DashboardActionConfirmRawConversion:
		startPreflightedSessionLaunch(c, action.Launch, action.Receipt)
	case tui.DashboardActionReplaceResumeRepositoryOrigin:
		progress := progressNotice{c.dashboard.SetNotice(l10n.T("Checking replacement origin…"))}
		submittedRepositoryID := action.RepositoryID
		generation := c.dashboard.SessionPreflightGeneration()
		sessionID, repositoryID, replacement, launch := action.SessionID, action.RepositoryID, action.Replacement, action.Launch
		repositoryOwner := c.sessionNoticeLabel(sessionID)
		spawnCancellableIO(jobSaves, trackSession(c.criticalOperations, repositoryOwner), l10n.F("updating repository for %s", repositoryOwner), c.dashboardIoTx,
			func(*atomic.Bool) (resumeRepositoryPreflightApply, error) {
				ctx := context.Background()
				preflight, err := actionDaemonRequest(ctx, ConnectOrStart, func(daemonClient *client.DaemonClient) (core.ResumeRepositorySourcePreflight, error) {
					return daemonClient.ReplaceResumeRepositoryOrigin(ctx, sessionID, repositoryID, replacement)
				})
				if err != nil {
					return resumeRepositoryPreflightApply{}, err
				}
				return resumeRepositoryPreflightApply{preflight: preflight}, nil
			},
			func(apply resumeRepositoryPreflightApply, err error) dashboardIoUpdate {
				return dashboardIoUpdateResumeRepositoryPreflight{progressNotice: progress, generation: generation, launch: launch, submittedRepositoryID: &submittedRepositoryID, apply: apply, err: err}
			})
	case tui.DashboardActionValidateProjectDirectory:
		inputContext := c.dashboard.PathInputContext()
		progress := progressNotice{c.dashboard.SetNotice(l10n.T("Checking project directory…"))}
		directory := action.Directory
		spawnProjectDirectoryValidation(c, action.TargetTemplateID, directory,
			func(preflight client.PreflightNew, err error) dashboardIoUpdate {
				update := dashboardIoUpdateProjectValidation{progressNotice: progress, context: inputContext, directory: directory, err: err}
				if err == nil {
					update.resolved = *preflight.ProjectDirectory
					update.options = preflight.ManagedWorktree
					update.reviewNotice = preflight.ReviewNotice
				}
				return update
			})
	case tui.DashboardActionValidateReplacementDirectory:
		inputContext := c.dashboard.PathInputContext()
		progress := progressNotice{c.dashboard.SetNotice(l10n.T("Checking the directory…"))}
		spawnProjectDirectoryValidation(c, action.TargetTemplateID, action.Directory,
			func(preflight client.PreflightNew, err error) dashboardIoUpdate {
				update := dashboardIoUpdateReplacementDirectoryValidation{progressNotice: progress, context: inputContext, err: err}
				if err == nil {
					update.resolved = *preflight.ProjectDirectory
					update.plain = preflight.PlainDirectory
				}
				return update
			})
	case tui.DashboardActionConfirmMissingDirectoryResume:
		startPreflightedSessionLaunch(c, action.Launch, action.Receipt)
	case tui.DashboardActionPreflightCreateSession:
		startCreateSessionPreflight(c, action.Launch)
	case tui.DashboardActionRepairRepositoryRemotes:
		notice := c.dashboard.SetNotice(l10n.T("Repairing Git tracking…"))
		var generation *uint64
		if _, preflight := action.Retry.(tui.DashboardActionPreflightCreateSession); preflight {
			current := c.dashboard.SessionPreflightGeneration()
			generation = &current
		}
		if generation != nil {
			c.cancelSessionPreflight()
			c.dashboard.BeginRemoteSessionPreflight(*generation)
		}
		bundleID, repairs, retry := action.BundleID, action.Repairs, action.Retry
		directory := repairProjectDirectory(retry)
		cancelled, _ := spawnCancellableIOWithToken(jobSaves, c.criticalOperations, l10n.T("repairing Git tracking"), c.dashboardIoTx,
			func(*atomic.Bool) (struct{}, error) {
				ctx := context.Background()
				return actionDaemonRequest(ctx, ConnectOrStart, func(daemonClient *client.DaemonClient) (struct{}, error) {
					return struct{}{}, daemonClient.RepairRepositoryRemotes(ctx, bundleID, repairs, directory)
				})
			},
			func(_ struct{}, err error) dashboardIoUpdate {
				return dashboardIoUpdateRepositoryRemotesRepaired{notice: notice, generation: generation, retry: retry, err: err}
			})
		if generation != nil {
			c.sessionPreflightCancel = &sessionPreflight{generation: *generation, cancelled: cancelled}
		}
	case tui.DashboardActionCreateSession:
		startSessionLaunch(c, action)
	case tui.DashboardActionPreviewContainerUpgrade:
		progress := progressNotice{c.dashboard.SetNotice(l10n.T("Checking container upgrade…"))}
		updates := c.dashboardIoTx
		sessionID, upgradeOnly := action.SessionID, action.UpgradeOnly
		core.Spawn(func() struct{} {
			ctx := context.Background()
			preview, err := actionHTTPRequest(ctx, ConnectOrStart, func(api *client.HttpDaemonClient) (core.ContainerUpgradePreview, error) {
				return api.PreviewContainerUpgrade(ctx, sessionID)
			})
			report(updates, dashboardIoUpdate(dashboardIoUpdateContainerUpgradePreview{
				progressNotice: progress, sessionID: sessionID, upgradeOnly: upgradeOnly, preview: preview, err: err,
			}))
			return struct{}{}
		})
	case tui.DashboardActionUpgradeContainer:
		updates := c.dashboardIoTx
		guard := c.criticalOperations.Begin(l10n.T("submitting container upgrade"))
		request := action.Request
		core.Spawn(func() struct{} {
			ctx := context.Background()
			_, err := actionHTTPRequest(ctx, ConnectOrStart, func(api *client.HttpDaemonClient) (struct{}, error) {
				return struct{}{}, api.UpgradeContainer(ctx, &request)
			})
			guard.Release()
			report(updates, dashboardIoUpdate(dashboardIoUpdateContainerUpgradeQueued{err: err}))
			return struct{}{}
		})
	case tui.DashboardActionRestartSession:
		session, ok := c.controller.State.Sessions.Get(action.SessionID)
		if !ok {
			return nil
		}
		profileID, targetID := session.LastProfile, session.TargetTemplateID
		request := c.beginLifecycleOperation(action.SessionID, tui.SessionOperationKindResuming)
		c.dashboard.SetNotice(l10n.T("Restarting session…"))
		sessionID, acknowledge := action.SessionID, action.AcknowledgeContainerRecreation
		spawnLifecycleOperation(request, c.criticalOperations, func(_ *atomic.Bool, admission lifecycleSubmission) (daemonfeed.LifecycleSuccess, error) {
			if _, err := awaitSessionLifecycle(admission, client.SessionLifecycleRequestRestart{
				SessionID: sessionID, AcknowledgeContainerRecreation: acknowledge,
			}); err != nil {
				return nil, err
			}
			return daemonfeed.LifecycleSuccessResumed{ProfileID: profileID, TargetID: targetID}, nil
		})
	case tui.DashboardActionNotificationSkip:
	case tui.DashboardActionAskDecisionQuestion:
		spawnDecisionQuestion(action, c.dashboardIoTx, c.criticalOperations)
	case tui.DashboardActionRespondDecision:
		spawnDecisionResponse(action, c.dashboardIoTx, c.criticalOperations)
	case tui.DashboardActionOpen:
		c.openChatSession(action.SessionID)
	case tui.DashboardActionResumeSession:
		startSessionLaunch(c, action)
	case tui.DashboardActionMoveSession:
		if action.PreparationRequestID != nil {
			startMovePreparation(c, action)
			return nil
		}
		startPreparedMove(c, action)
	case tui.DashboardActionCancelMove:
		name := c.sessionNoticeLabel(action.SessionID)
		c.dashboard.SetNotice(l10n.F("Cancelling the move for %s…", name), name)
		updates := c.dashboardIoTx
		sessionID, operationID := action.SessionID, action.OperationID
		core.Spawn(func() struct{} {
			ctx := context.Background()
			_, err := actionDaemonRequest(ctx, ConnectOrStart, func(daemonClient *client.DaemonClient) (struct{}, error) {
				return struct{}{}, daemonClient.CancelMove(ctx, sessionID, &operationID)
			})
			report(updates, dashboardIoUpdate(dashboardIoUpdateMoveCancellationRequested{sessionID: sessionID, err: err}))
			return struct{}{}
		})
	case tui.DashboardActionRetryMove:
		startMoveRetry(c, action.Operation)
	case tui.DashboardActionResumeMove:
		operation := action.Operation
		workspaceID := c.workspaceID
		if operation.RecoverySession != nil {
			workspaceID = operation.RecoverySession.WorkspaceID
		}
		size, mounts := core.RequestedContainerSettings(c.controller.Config.Targets[operation.SourceTargetTemplateID], operation.SourceResourceAllocation, operation.SourceAdditionalMounts)
		startSessionLaunch(c, tui.DashboardActionResumeSession{
			WorkspaceID:        workspaceID,
			SessionID:          operation.Selection.SessionID,
			ProfileID:          operation.SourceProfileID,
			TargetTemplateID:   operation.SourceTargetTemplateID,
			AdditionalMounts:   mounts,
			ResourceAllocation: size,
			DiscardQueue:       true,
		})
	case tui.DashboardActionPromptSession:
		updates := c.dashboardIoTx
		sessionID, text := action.SessionID, action.Text
		core.Spawn(func() struct{} {
			ctx := context.Background()
			err := func() error {
				api, err := apiClientConnect(ctx)
				if err != nil {
					return err
				}
				_, err = api.prompt(ctx, sessionID, text)
				return err
			}()
			report(updates, dashboardIoUpdate(dashboardIoUpdateBlockerPromptSent{sessionID: sessionID, err: err}))
			return struct{}{}
		})
	case tui.DashboardActionResolveSuspendBlockers:
		updates := c.dashboardIoTx
		sessionID, requestID := action.SessionID, action.RequestID
		core.Spawn(func() struct{} {
			ctx := context.Background()
			result, err := actionDaemonRequest(ctx, ConnectOrStart, func(daemonClient *client.DaemonClient) (core.ResolveSuspendBlockersResponse, error) {
				return daemonClient.ResolveSuspendBlockers(ctx, sessionID)
			})
			report(updates, dashboardIoUpdate(dashboardIoUpdateSuspendBlockersResolved{
				sessionID: sessionID, requestID: requestID, result: result, err: err,
			}))
			return struct{}{}
		})
	case *tui.DashboardActionListKeep:
		spawnKeepListing(c, action)
	case tui.DashboardActionSuspendPreflight:
		updates := c.dashboardIoTx
		sessionID, requestID := action.SessionID, action.RequestID
		core.Spawn(func() struct{} {
			ctx := context.Background()
			preflight, err := actionDaemonRequest(ctx, ConnectOrStart, func(daemonClient *client.DaemonClient) (core.SuspendPreflight, error) {
				return daemonClient.SuspendPreflight(ctx, sessionID, false, false, false)
			})
			report(updates, dashboardIoUpdate(dashboardIoUpdateSuspendPreflight{
				sessionID: sessionID, requestID: requestID, preflight: preflight, err: err,
			}))
			return struct{}{}
		})
	case tui.DashboardActionSuspend:
		startSuspension(c, action.SessionID, action.Consent)
	case tui.DashboardActionCreateBundle:
		progress := progressNotice{c.dashboard.SetNotice(l10n.T("Preparing project…"))}
		spawnCreateBundle(progress, action.RequestID, action.Sources, c.dashboardIoTx, c.criticalOperations)
	case tui.DashboardActionCreateProject:
		progress := progressNotice{c.dashboard.SetNotice(l10n.T("Creating project…"))}
		spawnCreateProject(progress, action.RequestID, action.Request, c.dashboardIoTx, c.criticalOperations)
	case tui.DashboardActionRemoveBundle:
		spawnRemoveBundle(action.RequestID, action.BundleID, c.dashboardIoTx, c.criticalOperations)
	case tui.DashboardActionDestroyStopped:
		request := c.beginLifecycleOperation(action.SessionID, tui.SessionOperationKindDestroying)
		sessionID := action.SessionID
		spawnLifecycleOperation(request, c.criticalOperations, func(_ *atomic.Bool, admission lifecycleSubmission) (daemonfeed.LifecycleSuccess, error) {
			if _, err := awaitSessionLifecycle(admission, client.SessionLifecycleRequestDestroyStopped{SessionID: sessionID}); err != nil {
				return nil, err
			}
			return daemonfeed.LifecycleSuccessDestroyedStopped{}, nil
		})
	case tui.DashboardActionForceDestroy:
		request := c.beginLifecycleOperation(action.SessionID, tui.SessionOperationKindDestroying)
		sessionID := action.SessionID
		spawnLifecycleOperation(request, c.criticalOperations, func(_ *atomic.Bool, admission lifecycleSubmission) (daemonfeed.LifecycleSuccess, error) {
			if _, err := awaitSessionLifecycle(admission, client.SessionLifecycleRequestForceDestroy{SessionID: sessionID}); err != nil {
				return nil, err
			}
			return daemonfeed.LifecycleSuccessForceDestroyed{}, nil
		})
	case tui.DashboardActionCancelOperation:
		name := c.sessionNoticeLabel(action.SessionID)
		progress := progressNotice{c.dashboard.SetNotice(l10n.F("Cancelling %s for %s…", strings.ToLower(action.Kind.Label()), name), name)}
		if operation := c.lifecycleOperations[action.SessionID]; operation != nil {
			operation.cancelled.Store(true)
			// The operation's end takes the notice down. Without a local
			// operation to wait for, the daemon's answer does.
			operation.notice, progress = progress.notice, progressNotice{}
		}
		daemonSessionID := action.SessionID
		updates := c.dashboardIoTx
		core.Spawn(func() struct{} {
			ctx := context.Background()
			_, err := actionDaemonRequest(ctx, ConnectOrStart, func(daemonClient *client.DaemonClient) (struct{}, error) {
				return struct{}{}, daemonClient.CancelLifecycle(ctx, daemonSessionID)
			})
			report(updates, dashboardIoUpdate(dashboardIoUpdateLifecycleCancellation{progressNotice: progress, sessionID: daemonSessionID, err: err}))
			return struct{}{}
		})
	}
	return nil
}

// startPreparedMove submits the move the person confirmed, from the
// preparation the wizard retained.
func startPreparedMove(c *dashboardContext, action tui.DashboardActionMoveSession) {
	sessionID := action.SessionID
	preparation := c.dashboard.TakeMovePreparation(sessionID, action.PreparedMove)
	if preparation == nil {
		c.dashboard.SetFailureNotice(l10n.T("Move confirmation expired; prepare the move again."))
		return
	}
	if preparation.ContainerResize {
		progress := progressNotice{c.dashboard.SetNotice(l10n.T("Saving container size and mounts…"))}
		spawnDashboardContainerSettings(progress, containerSettingsRequest{
			sessionID: sessionID,
			resize:    &core.MoveSessionRequest{Preparation: *preparation, ExpectedProvider: action.ExpectedProvider},
		}, c.sessionNoticeLabel(sessionID), c.dashboardIoTx, c.criticalOperations)
		return
	}
	name := c.sessionNoticeLabel(sessionID)
	c.dashboard.SetNotice(l10n.F("Moving %s…", name), name)
	operationID := preparation.OperationID
	c.startupPrompts.beginMove(sessionID, &operationID)
	request := c.beginLifecycleOperation(sessionID, tui.SessionOperationKindMoving)
	if action.ExpectedProvider != nil {
		if source := c.dashboard.SessionRecord(sessionID); source != nil {
			snapshot := *source
			operation := c.lifecycleOperations[sessionID]
			operation.moveSource = &snapshot
			operation.moveChoice = &tui.ProfileChoice{ID: *action.ProfileID, ExpectedProvider: action.ExpectedProvider, Invalid: true}
		}
	}
	c.dashboard.SetStandbyMoveOrigin(sessionID, composerMoveOrigin(&c.startupPrompts, sessionID))
	prepared, queue := *preparation, action.Queue
	spawnLifecycleOperation(request, c.criticalOperations, func(cancelled *atomic.Bool, admission lifecycleSubmission) (daemonfeed.LifecycleSuccess, error) {
		ctx := context.Background()
		return actionDaemonRequest(ctx, ConnectOrStart, func(daemonClient *client.DaemonClient) (daemonfeed.LifecycleSuccess, error) {
			outcome, err := submitAndFollowMove(ctx, cancelled, admission, daemonClient, sessionID, core.MoveSessionRequest{
				Preparation:             prepared,
				ExpectedProvider:        action.ExpectedProvider,
				Queue:                   queue,
				AcknowledgeInterruption: prepared.Active,
			})
			if err != nil {
				return nil, err
			}
			if outcome.Outcome == "failed" || outcome.Outcome == "cancelled" {
				return nil, moveOutcomeError(outcome, nil)
			}
			return daemonfeed.LifecycleSuccessMoved{Outcome: outcome}, nil
		})
	})
}

// validateMoveProvider checks the automatic choice against the live provider
// without drawing another account. Named profiles do not need this check.
func validateMoveProvider(ctx context.Context, api *client.HttpDaemonClient, provider core.QuotaProvider, selection *core.MoveSelection) error {
	if provider == nil {
		return nil
	}
	if selection.ProfileID == nil {
		return errors.New(l10n.T("Move confirmation expired; prepare the move again."))
	}
	selected, err := api.SelectProviderProfile(ctx, client.ProviderProfileSelectionRequest{
		Provider:            provider,
		ProfileID:           selection.ProfileID,
		TargetTemplateID:    selection.TargetTemplateID,
		MoveSessionID:       &selection.SessionID,
		HasAdditionalMounts: selection.AdditionalMounts != nil && len(*selection.AdditionalMounts) > 0,
		// The settings the Move will be prepared with, so the daemon checks
		// the Move that launches.
		AdditionalMounts:        selection.AdditionalMounts,
		ResourceAllocation:      selection.ResourceAllocation,
		ClearResourceAllocation: selection.ClearResourceAllocation,
	})
	if err != nil {
		return err
	}
	if selected != *selection.ProfileID {
		return errors.New(l10n.F("Selected profile %s is no longer available. Choose a profile again.", *selection.ProfileID))
	}
	return nil
}

func prepareMoveWithProvider(ctx context.Context, api *client.HttpDaemonClient, provider core.QuotaProvider, selection core.MoveSelection) (core.MovePreparation, error) {
	if err := validateMoveProvider(ctx, api, provider, &selection); err != nil {
		return core.MovePreparation{}, err
	}
	return api.PrepareMoveSession(ctx, selection)
}

// startMoveRetry prepares and submits a retried move, or reopens recovery
// for an operation whose queue was not admitted yet.
func startMoveRetry(c *dashboardContext, operation core.MoveOperation) {
	sessionID := operation.Selection.SessionID
	if session, ok := c.controller.State.Sessions.Get(sessionID); !operation.QueueAdmissionStarted && ok && session.State.IsActive() {
		c.dashboard.BeginMoveRecovery(operation)
		return
	}
	name := c.sessionNoticeLabel(sessionID)
	c.dashboard.SetNotice(l10n.F("Retrying move for %s…", name), name)
	c.startupPrompts.beginMove(sessionID, nil)
	request := c.beginLifecycleOperation(sessionID, tui.SessionOperationKindMoving)
	c.dashboard.SetStandbyMoveOrigin(sessionID, composerMoveOrigin(&c.startupPrompts, sessionID))
	preparedUpdates := c.dashboardIoTx
	spawnLifecycleOperation(request, c.criticalOperations, func(cancelled *atomic.Bool, admission lifecycleSubmission) (daemonfeed.LifecycleSuccess, error) {
		selection := operation.Selection
		queue := operation.Queue
		operationID := operation.OperationID
		ctx := context.Background()
		return actionDaemonRequest(ctx, ConnectOrStart, func(daemonClient *client.DaemonClient) (daemonfeed.LifecycleSuccess, error) {
			api, err := daemonClient.HTTP(ctx)
			if err != nil {
				return nil, err
			}
			preparation, err := api.PrepareMoveSession(ctx, selection)
			if err != nil {
				return nil, err
			}
			report(preparedUpdates, dashboardIoUpdate(dashboardIoUpdateMoveOriginPrepared{
				sessionID:       sessionID,
				moveOperationID: preparation.OperationID,
				operation:       cancelled,
			}))
			outcome, err := submitAndFollowMove(ctx, cancelled, admission, daemonClient, sessionID, core.MoveSessionRequest{
				Preparation: preparation,
				Queue:       &queue,
				// Retry did not present a new interruption warning.
				AcknowledgeInterruption: false,
			})
			if err != nil {
				return nil, err
			}
			if outcome.Outcome == "failed" || outcome.Outcome == "cancelled" {
				return nil, moveOutcomeError(outcome, &operationID)
			}
			return daemonfeed.LifecycleSuccessMoved{Outcome: outcome}, nil
		})
	})
}

// moveOutcomeDetail is a failed move's error, or a stand-in when it named
// none.
func moveOutcomeDetail(outcome core.MoveOutcome) string {
	if outcome.Error != nil {
		return *outcome.Error
	}
	return l10n.T("no further details")
}

// moveOutcomeError is the error of a move that failed or was cancelled; a
// retry names the operation it retried.
func moveOutcomeError(outcome core.MoveOutcome, retriedOperation *string) error {
	detail := moveOutcomeDetail(outcome)
	switch {
	case retriedOperation == nil && outcome.Outcome == "cancelled":
		return l10n.Errorf("move cancelled: %s", detail)
	case retriedOperation == nil:
		return l10n.Errorf("move failed: %s", detail)
	case outcome.Outcome == "cancelled":
		return l10n.Errorf("move retry cancelled (operation %s): %s", *retriedOperation, detail)
	default:
		return l10n.Errorf("move retry failed (operation %s): %s", *retriedOperation, detail)
	}
}

// composerMoveOrigin is the move a standby composer's prompts wait for.
func composerMoveOrigin(prompts *startupPrompts, sessionID string) *chat.ComposerMoveOrigin {
	generation, id, ok := prompts.moveOrigin(sessionID)
	if !ok {
		return nil
	}
	return &chat.ComposerMoveOrigin{Generation: generation, ID: id}
}

// submitAndFollowMove submits a move through the admission and waits for
// it, asking the daemon to cancel it once the person cancels the operation.
func submitAndFollowMove(
	ctx context.Context,
	cancelled *atomic.Bool,
	admission lifecycleSubmission,
	daemonClient *client.DaemonClient,
	sessionID string,
	request core.MoveSessionRequest,
) (core.MoveOutcome, error) {
	receipt, err := admission.submit(ctx, daemonClient, client.SessionLifecycleRequestMove{Request: request})
	if err != nil {
		return core.MoveOutcome{}, err
	}
	// Dropping the wait future stops waiting without stopping the daemon's
	// operation, which is what cancelling the wait's context does.
	waitCtx, stopWaiting := context.WithCancel(ctx)
	defer stopWaiting()
	type waited struct {
		completion client.LifecycleCompletion
		err        error
	}
	done := make(chan waited, 1)
	go func() {
		completion, err := daemonClient.WaitSessionLifecycle(waitCtx, receipt)
		done <- waited{completion: completion, err: err}
	}()
	poll := time.NewTicker(50 * time.Millisecond)
	defer poll.Stop()
	for {
		if cancelled.Load() {
			stopWaiting()
			cancelCtx, cancelDone := context.WithTimeout(ctx, 10*time.Second)
			_, err := actionDaemonRequest(cancelCtx, ConnectOrStart, func(other *client.DaemonClient) (struct{}, error) {
				return struct{}{}, other.CancelLifecycle(cancelCtx, sessionID)
			})
			timedOut := cancelCtx.Err() != nil
			cancelDone()
			if timedOut {
				// Rust's timeout error reads "deadline has elapsed".
				return core.MoveOutcome{}, l10n.Errorf("request move cancellation: %w", errors.New("deadline has elapsed")) //l10n:ignore the cause, as Rust's timeout error read it
			}
			if err != nil {
				return core.MoveOutcome{}, err
			}
			return core.MoveOutcome{}, l10n.Errorf("move cancellation requested for %s", sessionID)
		}
		select {
		case result := <-done:
			if result.err != nil {
				return core.MoveOutcome{}, result.err
			}
			return lifecycleMoveOutcome(result.completion)
		case <-poll.C:
		}
	}
}

// startMovePreparation begins read-only preparation from either wizard
// input or an attachment reply.
func startMovePreparation(c *dashboardContext, action tui.DashboardAction) {
	move, ok := action.(tui.DashboardActionMoveSession)
	if !ok || move.PreparationRequestID == nil {
		return
	}
	requestID := *move.PreparationRequestID
	updates := c.dashboardIoTx
	selection := move.MoveSelection
	sessionID := selection.SessionID
	core.Spawn(func() struct{} {
		ctx := context.Background()
		preparation, err := actionHTTPRequest(ctx, ConnectOrStart, func(api *client.HttpDaemonClient) (core.MovePreparation, error) {
			return prepareMoveWithProvider(ctx, api, move.ExpectedProvider, selection)
		})
		report(updates, dashboardIoUpdate(dashboardIoUpdateMovePrepared{
			sessionID: sessionID, requestID: requestID, preparation: preparation, err: err,
		}))
		return struct{}{}
	})
}

// spawnProjectDirectoryValidation asks the daemon, in the background, to
// resolve and classify directory on target. A successful answer always names
// the resolved directory. deliver words the answer for the screen that asked.
// The screen drops the answer unless it still shows the same draft
// (tui.DashboardState.PathInputContext), and an edit cancels the request
// before it finishes (trackPathInput).
func spawnProjectDirectoryValidation(c *dashboardContext, targetID, directory string, deliver func(client.PreflightNew, error) dashboardIoUpdate) {
	cancelled, _ := spawnCancellableIOWithToken(jobReads, c.criticalOperations, l10n.T("validating project directory"), c.dashboardIoTx,
		func(cancelled *atomic.Bool) (client.PreflightNew, error) {
			preflight, err := machineRequest(cancelled, func(ctx context.Context, api *client.HttpDaemonClient) (client.PreflightNew, error) {
				return api.ValidateProjectDirectory(ctx, targetID, directory)
			})
			if err == nil && preflight.ProjectDirectory == nil {
				err = errors.New("bare preflight returned no directory") //l10n:ignore internal invariant that never reaches a person
			}
			return preflight, err
		},
		deliver)
	c.trackPathInput(cancelled)
}

func startResumeRepositoryPreflight(c *dashboardContext, launch tui.DashboardAction) error {
	generation := c.dashboard.SessionPreflightGeneration()
	resume, ok := launch.(tui.DashboardActionResumeSession)
	if !ok {
		return errors.New("repository preflight did not receive a resume launch") //l10n:ignore internal invariant that never reaches a person
	}
	progress := progressNotice{c.dashboard.SetNotice(l10n.T("Checking checkpoint repository history…"))}
	spawnIO("checking checkpoint repositories", c.dashboardIoTx,
		func() (resumeRepositoryPreflightApply, error) {
			ctx := context.Background()
			preflight, err := actionDaemonRequest(ctx, ConnectOrStart, func(daemonClient *client.DaemonClient) (core.ResumeRepositorySourcePreflight, error) {
				return daemonClient.ResumeRepositoryPreflight(ctx, client.ResumeRepositoryPreflightRequest{SessionID: resume.SessionID, ProfileID: &resume.ProfileID, TargetID: resume.TargetTemplateID})
			})
			if err != nil {
				return resumeRepositoryPreflightApply{}, err
			}
			return resumeRepositoryPreflightApply{preflight: preflight}, nil
		},
		func(apply resumeRepositoryPreflightApply, err error) dashboardIoUpdate {
			return dashboardIoUpdateResumeRepositoryPreflight{progressNotice: progress, generation: generation, launch: launch, submittedRepositoryID: nil, apply: apply, err: err}
		})
	return nil
}

// A repair can come from the open wizard or from launch registration.
// Both retries retain the original folder even if the workspace changed.
func repairProjectDirectory(retry tui.DashboardAction) *string {
	if preflight, ok := retry.(tui.DashboardActionPreflightCreateSession); ok {
		retry = preflight.Launch
	}
	if create, ok := retry.(tui.DashboardActionCreateSession); ok && create.BundleID == "" {
		return create.ProjectDirectory
	}
	return nil
}

// startCreateSessionPreflight resolves the network plan for an isolated
// creation while the wizard remains visible. Every Git and network
// operation is supervised by the cancellable blocking worker; the terminal
// event loop only receives the finished plan.
func startCreateSessionPreflight(c *dashboardContext, launch tui.DashboardAction) {
	create, ok := launch.(tui.DashboardActionCreateSession)
	if !ok {
		failCreateSessionPreflight(c, "invalid session preflight request")
		return
	}
	target, ok := c.controller.Config.Targets[create.TargetTemplateID]
	if !ok {
		failCreateSessionPreflight(c, l10n.F("unknown target template %q", create.TargetTemplateID))
		return
	}
	if core.IsBareProjectTarget(target) {
		// Raw local targets have no network source plan and are validated by
		// the existing project-directory flow.
		c.dashboard.FinishLaunchCheck()
		startSessionLaunch(c, launch)
		return
	}
	request := client.NewSessionPreflightRequest{
		ProfileID:        create.ProfileID,
		WorkspaceID:      create.WorkspaceID,
		BundleID:         create.BundleID,
		TargetID:         create.TargetTemplateID,
		ProjectDirectory: create.ProjectDirectory,
		AdditionalMounts: create.AdditionalMounts,
		RemoteRepairs:    []core.LocalRemoteRepair{},
	}
	generation := c.dashboard.SessionPreflightGeneration()
	c.cancelSessionPreflight()
	c.dashboard.BeginRemoteSessionPreflight(generation)
	cancelled := spawnCancellableHTTP(c.criticalOperations, l10n.T("resolving session repositories"), c.dashboardIoTx,
		func(ctx context.Context) (remotePreflightOutcome, error) {
			return actionHTTPRequest(ctx, ConnectOrStart, func(api *client.HttpDaemonClient) (remotePreflightOutcome, error) {
				preflight, err := api.PreflightNewSession(ctx, &request)
				if err != nil {
					return nil, err
				}
				return remotePreflightOutcomeFrom(preflight), nil
			})
		},
		func(outcome remotePreflightOutcome, err error) dashboardIoUpdate {
			return dashboardIoUpdateRemotePreflight{generation: generation, launch: launch, outcome: outcome, err: err}
		})
	c.sessionPreflightCancel = &sessionPreflight{generation: generation, cancelled: cancelled}
}

// failCreateSessionPreflight ends a creation check that could not start, so
// the review offers Retry instead of waiting on a check that is not
// running.
func failCreateSessionPreflight(c *dashboardContext, failure string) {
	generation := c.dashboard.SessionPreflightGeneration()
	worded := tui.PrerequisiteFailure(errors.New(failure))
	c.dashboard.ApplyRemoteSessionPreflight(generation, nil, nil, &worded)
	c.dashboard.SetFailureNotice(failure)
}

func startArchiveRestore(c *dashboardContext, action tui.DashboardActionRestoreArchivedSession) {
	c.dashboard.SetNotice(l10n.T("Restoring the archived session…"))
	spawnDashboardRestoreSession(archiveRestoreRequest(action), action, c.dashboardIoTx, c.lifecycleUpdatesTx, c.criticalOperations)
}

func archiveRestoreRequest(action tui.DashboardActionRestoreArchivedSession) client.WikiRestoreRequest {
	return client.WikiRestoreRequest{
		WikiID:             action.WikiID,
		WorkspaceID:        action.WorkspaceID,
		ProfileID:          action.ProfileID,
		TargetTemplateID:   action.TargetTemplateID,
		ProjectDirectory:   nil,
		AdditionalMounts:   action.AdditionalMounts,
		ResourceAllocation: action.ResourceAllocation,
	}
}

func startSessionLaunch(c *dashboardContext, action tui.DashboardAction) {
	startSessionLaunchWithRepositoryPreflight(c, action, nil)
}

func startPreflightedSessionLaunch(c *dashboardContext, action tui.DashboardAction, repositoryPreflight core.ResumeRepositorySourceReceipt) {
	// An advisory receipt names no recovery copy, so Resume reads it as no
	// receipt (controller.AdvisoryResumeRepositoryReceipt), and a failed first
	// launch's retry refuses any receipt. Send none.
	if repositoryPreflight.CheckpointSha256 == "" {
		startSessionLaunch(c, action)
		return
	}
	startSessionLaunchWithRepositoryPreflight(c, action, &repositoryPreflight)
}

// resumeSessionRequest is the daemon request for a Resume the dashboard
// launched, including the directory and edit restore a person chose when the
// session's own directory was gone.
func resumeSessionRequest(launch tui.DashboardActionResumeSession, repositoryPreflight *core.ResumeRepositorySourceReceipt) client.ResumeSessionRequest {
	return client.ResumeSessionRequest{
		SessionID:               launch.SessionID,
		WorkspaceID:             launch.WorkspaceID,
		ProfileID:               launch.ProfileID,
		TargetTemplateID:        launch.TargetTemplateID,
		AdditionalMounts:        launch.AdditionalMounts,
		ResourceAllocation:      launch.ResourceAllocation,
		DiscardQueue:            launch.DiscardQueue,
		RepositoryPreflight:     repositoryPreflight,
		ProjectDirectory:        launch.ProjectDirectory,
		RestoreUncommittedEdits: launch.RestoreUncommittedEdits,
	}
}

func startSessionLaunchWithRepositoryPreflight(c *dashboardContext, action tui.DashboardAction, repositoryPreflight *core.ResumeRepositorySourceReceipt) {
	var workspaceAvailable bool
	switch launch := action.(type) {
	case tui.DashboardActionCreateSession:
		workspaceAvailable = launch.WorkspaceID != ""
	case tui.DashboardActionResumeSession:
		workspaceAvailable = launch.WorkspaceID != ""
	default:
		_, workspaceAvailable = c.dashboard.ActiveWorkspaceID()
	}
	if !workspaceAvailable {
		c.dashboard.SetNotice(l10n.T("Select a workspace before starting a session."))
		return
	}
	switch launch := action.(type) {
	case tui.DashboardActionCreateSession:
		// Rust debug_asserts that a create launch carries no repository
		// preflight; only a confirmed raw conversion of a resume has one.
		notice := c.dashboard.SetNotice(tui.DashboardActionAnnotateLaunchNotice(launch, l10n.T("Preparing session launch…")))
		var goSave *goRecipeSave
		if remembered := c.dashboard.RememberGoLaunch(launch); remembered != nil {
			goSave = &goRecipeSave{directory: remembered.Directory, recipe: remembered.Recipe, global: remembered.SaveAsDefault}
		}
		spawnDashboardCreateSession(launch, goSave, notice, c.dashboardIoTx, c.lifecycleUpdatesTx, c.criticalOperations)
	case tui.DashboardActionResumeSession:
		name := c.sessionNoticeLabel(launch.SessionID)
		c.dashboard.SetNotice(resumeProgressNotice(name, launch.ProfileID, launch.TargetTemplateID), name)
		// Resume places historical work in the workspace where the explicit
		// request began, even if another tab is selected later.
		request := c.beginLifecycleOperation(launch.SessionID, tui.SessionOperationKindResuming)
		c.dashboard.SetResumeDestination(launch.SessionID, launch.ProfileID, launch.TargetTemplateID)
		resume := resumeSessionRequest(launch, repositoryPreflight)
		spawnLifecycleOperation(request, c.criticalOperations, func(_ *atomic.Bool, admission lifecycleSubmission) (daemonfeed.LifecycleSuccess, error) {
			if _, err := awaitSessionLifecycle(admission, client.SessionLifecycleRequestResume{Request: resume}); err != nil {
				return nil, err
			}
			return daemonfeed.LifecycleSuccessResumed{ProfileID: resume.ProfileID, TargetID: resume.TargetTemplateID}, nil
		})
	default:
		// Rust's `_ => unreachable!`. The message is built first so the
		// default is not a bare panic, which the sumtype check rejects.
		message := fmt.Sprintf("mount preflight only carries create or resume actions, got %T", launch)
		panic(message)
	}
}

// beginLifecycleOperation marks a session busy in the UI and hands back
// what runs its operation off the loop. The daemon owns lifecycle/recovery
// serialization.
func (c *dashboardContext) beginLifecycleOperation(sessionID string, kind tui.SessionOperationKind) lifecycleOperationRequest {
	c.cancelChatOpenFor(sessionID)
	c.dashboard.BeginSessionOperation(sessionID, kind, nil)
	// Park this session's composer without changing navigation. A Move can
	// belong to an unfocused pane; its draft must stay with it.
	if kind == tui.SessionOperationKindLaunching || kind == tui.SessionOperationKindResuming || kind == tui.SessionOperationKindMoving {
		if !c.dashboard.HasStandbyComposer(sessionID) {
			if active := c.chats[sessionID]; active != nil {
				if composer := active.TakeLiveComposer(); composer != nil {
					c.dashboard.AdoptStandbyComposer(sessionID, composer)
				}
			}
		}
		if kind != tui.SessionOperationKindMoving {
			c.dashboard.SetStandbyMoveOrigin(sessionID, nil)
		}
		// Resume is an explicit request to open a suspended conversation.
		if kind == tui.SessionOperationKindResuming {
			c.dashboard.SelectActiveSession(sessionID)
			c.dashboard.FocusPrompt()
		}
	}
	cancelled := new(atomic.Bool)
	noticeName := c.sessionNoticeLabel(sessionID)
	retirement := chatRetirementCapture(sessionID, c.chats, c.attachments)
	c.lifecycleOperations[sessionID] = &activeLifecycleOperation{
		retirement:     &retirement,
		cancelled:      cancelled,
		kind:           kind,
		suspendConsent: nil,
		noticeName:     noticeName,
	}
	// A stop closes the relay feed, and the chat must read that as the expected
	// end rather than a lost actor to chase.
	c.syncChatRetirement()
	return lifecycleOperationRequest{
		sessionID:   sessionID,
		sessionName: noticeName,
		kind:        kind,
		cancelled:   cancelled,
		updates:     c.lifecycleUpdatesTx,
	}
}

// spawnDaemonRestart restarts the daemon from this surface, off the event
// loop.
//
// Stopping and starting a daemon takes seconds and holds a file lock, so it
// can never run on the render loop. The outcome is a sentence for the
// notice bar rather than a silent success, for the same reason `mj daemon
// restart` now names the build that came up: a restart that lands on
// someone else's build must not look like the one that was asked for.
func spawnDaemonRestart(c *dashboardContext) {
	updates := c.dashboardIoTx
	cancelled := new(atomic.Bool)
	guard := c.criticalOperations.BeginCancellable(l10n.T("restarting the Mjolnir daemon"), cancelled)
	c.dashboard.SetNotice(l10n.T("Restarting the Mjolnir daemon..."))
	core.Spawn(func() struct{} {
		update := dashboardIoUpdateDaemonRestarted{}
		restarted, err := restartDaemonCancellable(context.Background(), cancelled)
		switch {
		case err != nil:
			update.err = l10n.Errorf("Could not restart the Mjolnir daemon: %w", err)
		case restarted.RunsThisBuild != nil && *restarted.RunsThisBuild:
			update.sentence = l10n.F("Mjolnir daemon restarted as PID %d, running this build.", restarted.Pid)
		default:
			update.sentence = l10n.F("Mjolnir daemon restarted as PID %d.", restarted.Pid)
		}
		report(updates, dashboardIoUpdate(update))
		guard.Release()
		return struct{}{}
	})
}

// spawnDaemonPlacement moves the daemon where a saved `[daemon]` setting
// says, off the event loop.
//
// Startup owns that decision: it compares where the daemon runs with the
// configuration and hands off to a daemon launched in the right place, so
// workers keep running. This only asks it now rather than at the next
// start, so quitting cancels it: the next start finishes the move.
func spawnDaemonPlacement(c *dashboardContext) {
	updates := c.dashboardIoTx
	cancelled := new(atomic.Bool)
	guard := c.criticalOperations.BeginCancellable(l10n.T("moving the Mjolnir daemon"), cancelled)
	c.dashboard.SetNotice(l10n.T("Moving the Mjolnir daemon where Settings say..."))
	core.Spawn(func() struct{} {
		update := dashboardIoUpdateDaemonRestarted{sentence: l10n.T("The Mjolnir daemon runs where Settings say.")}
		daemonClient, err := runCancellable(context.Background(), cancelled, ConnectOrStart)
		if err != nil {
			update = dashboardIoUpdateDaemonRestarted{err: l10n.Errorf("Could not move the Mjolnir daemon: %w", err)}
		} else {
			daemonClient.Close()
		}
		report(updates, dashboardIoUpdate(update))
		guard.Release()
		return struct{}{}
	})
}

// spawnWebRequest owns each web viewer dialog request, cancels stale
// polling, and observes background task failures.
func spawnWebRequest(c *dashboardContext, action tui.DashboardAction) {
	if c.webRequestCancel != nil {
		c.webRequestCancel()
	}
	c.webRequestCancel = nil
	c.webRequestGeneration++
	generation := c.webRequestGeneration
	cancellation, cancel := context.WithCancel(context.Background())
	c.webRequestCancel = cancel
	updates := c.dashboardIoTx
	_, inspecting := action.(tui.DashboardActionInspectWebListener)
	task := core.Spawn(func() error {
		daemonClient, err := client.ConnectExisting(cancellation)
		if err != nil {
			return err
		}
		defer daemonClient.Close()
		api, err := daemonClient.HTTP(cancellation)
		if err != nil {
			return err
		}
		switch action := action.(type) {
		case tui.DashboardActionRecoverWebViewer:
			if err := api.RecoverWebViewer(cancellation, action.Recovery); err != nil {
				// Another client may have recovered it since this dialog
				// loaded.
				access, accessErr := api.WebAccess(cancellation)
				if accessErr != nil {
					return accessErr
				}
				if _, failed := access.(client.WebViewerAccessFailed); failed {
					return err
				}
			}
		case tui.DashboardActionInspectWebListener:
			processes, inspectErr := api.InspectWebListener(cancellation)
			report(updates, dashboardIoUpdate(dashboardIoUpdateWebListeners{generation: generation, processes: processes, err: inspectErr}))
			return nil
		default:
		}
		for {
			access, err := api.WebAccess(cancellation)
			if err != nil {
				return err
			}
			_, starting := access.(client.WebViewerAccessStarting)
			report(updates, dashboardIoUpdate(dashboardIoUpdateWebAccess{generation: generation, access: access}))
			if !starting {
				return nil
			}
			select {
			case <-cancellation.Done():
				return cancellation.Err()
			case <-time.After(250 * time.Millisecond):
			}
		}
	})
	core.Spawn(func() struct{} {
		result, joinErr := task.Join(context.Background())
		if cancellation.Err() != nil {
			// Cancelled: the request was dropped on purpose.
			if joinErr != nil {
				slog.Warn("web viewer request task failed during cancellation", "error", joinErr)
			} else if result != nil && !errors.Is(result, context.Canceled) {
				slog.Warn("web viewer request failed during cancellation", "error", result)
			}
			return struct{}{}
		}
		err := result
		if joinErr != nil {
			err = l10n.Errorf("web viewer request task failed: %w", joinErr)
		}
		if err == nil {
			return struct{}{}
		}
		message := l10n.F("Could not complete the web viewer request: %s", client.FailureText(err))
		slog.Warn("web viewer request failed", "error", err)
		var update dashboardIoUpdate = dashboardIoUpdateWebAccessError{generation: generation, message: message}
		if inspecting {
			update = dashboardIoUpdateWebListeners{generation: generation, err: errors.New(message)}
		}
		report(updates, update)
		return struct{}{}
	})
}

func lifecycleMoveOutcome(reply client.LifecycleCompletion) (core.MoveOutcome, error) {
	if outcome, ok := reply.(client.LifecycleCompletionMoveOutcome); ok {
		return outcome.Outcome, nil
	}
	return core.MoveOutcome{}, l10n.Errorf("daemon returned an unexpected move reply")
}

func spawnNotificationDismissal(c *dashboardContext, action tui.DashboardAction) {
	dismissal, ok := action.(tui.DashboardActionDismissNotification)
	if !ok {
		return
	}
	tracker := c.criticalOperations
	sessionID, target := dismissal.SessionID, dismissal.Target
	spawnAsyncSave(&tracker, l10n.T("notification dismissal"), c.dashboardIoTx, 30*time.Second,
		func(ctx context.Context) (uint64, error) { return requestNotificationDismissal(ctx, sessionID, target) },
		func(ordinal uint64, err error) dashboardIoUpdate {
			return dashboardIoUpdateNotificationDismissed{sessionID: sessionID, target: target, ordinal: ordinal, err: err}
		})
}

func requestNotificationDismissal(ctx context.Context, sessionID string, target core.NotificationDismissal) (uint64, error) {
	return actionHTTPRequest(ctx, client.ConnectExisting, func(api *client.HttpDaemonClient) (uint64, error) {
		return api.DismissNotification(ctx, sessionID, target)
	})
}

func spawnPriorityAction(c *dashboardContext, action tui.DashboardActionPriorityAction) {
	tracker := c.criticalOperations
	incarnation, flightID, req := action.Incarnation, action.FlightID, action.Request
	label := l10n.T("notification dismissal")
	if req.Action == core.PriorityActionAcknowledgeWork {
		label = l10n.T("work completion acknowledgement")
	}
	spawnAsyncSave(&tracker, label, c.dashboardIoTx, 30*time.Second,
		func(ctx context.Context) (core.PriorityActionResult, error) {
			return actionHTTPRequest(ctx, client.ConnectExisting, func(api *client.HttpDaemonClient) (core.PriorityActionResult, error) {
				return api.PriorityAction(ctx, req)
			})
		},
		func(result core.PriorityActionResult, err error) dashboardIoUpdate {
			return dashboardIoUpdatePriorityActionFinished{
				incarnation: incarnation,
				flightID:    flightID,
				request:     req,
				result:      result,
				err:         err,
			}
		})
}

func spawnKeepListing(c *dashboardContext, request *tui.DashboardActionListKeep) {
	updates := c.dashboardIoTx
	core.Spawn(func() struct{} {
		ctx := request.Context
		page, err := actionDaemonRequest(ctx, ConnectOrStart, func(api *client.DaemonClient) (wiretypes.SessionListing, error) {
			return api.ListSessionFiles(ctx, request.SessionID, request.Path, "newest", true, request.Offset, request.Limit)
		})
		if ctx.Err() == nil {
			report(updates, dashboardIoUpdate(dashboardIoUpdateKeepListing{request, page, err}))
		}
		return struct{}{}
	})
}

type targetTestHandle struct {
	run       uint64
	cancelled *atomic.Bool
}

func (c *dashboardContext) openOrCopy(link, operation, copied, opening string) {
	if runningOverSSH(os.LookupEnv) {
		if err := c.copyText(link, copied); err != nil {
			c.dashboard.SetFailureNotice(err.Error())
		}
		return
	}
	c.dashboard.SetNotice(opening)
	spawnOpenBrowser(link, operation, copied, c.dashboardIoTx)
}
