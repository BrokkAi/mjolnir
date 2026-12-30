package daemon

import (
	"context"
	"maps"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/accounts"
	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/controller"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/profilecatalog"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
	"github.com/BrokkAi/mjolnir/go/internal/wiretypes"
)

// Hard-won: #1487: a first quota check could strand recovery, and waiting for it must not hold daemon handoff.
func TestQuotaOwnerWaitRechecksIdentityAndTurnWithoutHoldingHandoff(t *testing.T) {
	if !isolatedTestStore(t, quotaTestsModule) {
		return
	}
	for _, tc := range []string{"ready", "assessment-reconnect", "waiting-reconnect", "permission-reenabled", "recovery-off-child", "failure", "identity", "input", "handoff", "owner-stopped", "complete"} {
		t.Run(tc, func(t *testing.T) {
			home := t.TempDir()
			profile := core.NewHarnessProfile(core.HarnessKindClaude, home)
			config := core.DefaultConfig()
			config.Profiles = map[string]core.HarnessProfile{"claude": profile}
			session := runtimeTestSession("one", "workspace", core.SessionStateRunning)
			session.LastProfile = "claude"
			session.HarnessKind = core.HarnessKindClaude
			records := core.NewStateState()
			records.Sessions.Insert("one", session)
			if tc == "recovery-off-child" {
				relation := runtimeTestSubagent("one", "parent")
				relation.Kind = core.SubagentKindOracle
				relation.ProfileID = "claude"
				records.Subagents.Insert("one", core.SubagentMetadataFrom(&relation))
			}
			state := testRuntimeStateWith(t, controller.Controller{Config: config, State: records})
			identityFor := func(c *core.Config) string {
				p := c.Profiles["claude"]
				request := accounts.QuotaRefreshRequestForProfile("claude", &p, home)
				return request.CacheIdentity()
			}
			identity := identityFor(&config)
			reports := async.NewMutex(accounts.QuotaReportMap{"claude": {CacheIdentity: identity}})
			sender, feed := async.NewWatch(accounts.QuotaReportMap{"claude": {CacheIdentity: identity}})
			catalog := profilecatalog.NewProfileCatalogWithProbe(profilecatalog.CountingProbe(new(atomic.Int64)))
			catalog.Sync(&config)
			refresh := async.NewUnbounded[quotaRefreshIntent]()
			backend := NewApiBackend(state.sessionManager.Client(), noSessionStates, delegationExports{state})
			backend = backend.withQuotaReports(reports)
			backend = backend.withQuotaPublications(feed)
			backend = backend.withQuotaRefresh(refresh)
			backend = backend.WithProfileCatalog(catalog)
			state.installReportBackend(&backend)
			remote := continuationRemote(t)
			prepared := make(chan bool, 10)
			var permitted atomic.Bool
			permitted.Store(true)
			environment := continuationEnvironment(remote)
			environment.profile = func(string) (string, bool) { return "claude", true }
			environment.claim = func(string) claim {
				if permitted.Load() {
					return claimAllowed
				}
				if tc == "recovery-off-child" {
					return claimAnswerOnly
				}
				return claimBlocked
			}
			environment.quota = func(ctx context.Context, id string, view client.ManagedSessionView, answerOnly bool) (plan, error) {
				p, err := prepare(ctx, state, id, &view, answerOnly)
				_, pending := p.(planPending)
				prepared <- err == nil && pending
				return p, err
			}
			gate := core.NewGate()
			cancellation, cancel := context.WithCancel(t.Context())
			updates, task := spawnWithGate(environment, *remote.Updates, cancellation, gate)
			blocked := continuationTestView("one", true)
			continuationQuotaAssessed(&blocked)
			if tc == "complete" {
				a := blocked.Snapshot.Operational.Mut().Assessment
				action := core.AssessmentActionFinished
				a.Action = &action
				a.Status = core.StatusAssessed
			}
			noPrepared := func() {
				t.Helper()
				select {
				case x := <-prepared:
					t.Fatalf("unexpected preparation %v", x)
				default:
				}
			}
			noRequest := func() {
				t.Helper()
				if _, ok, _ := remote.Requests.Requests.TryRecv(); ok {
					t.Fatal("unexpected relay request")
				}
			}
			nextPrepared := func() bool {
				t.Helper()
				select {
				case p := <-prepared:
					return p
				case <-time.After(3 * time.Second):
					t.Fatal("no preparation within 3s")
					return false
				}
			}
			waitOwnerPending := func() {
				t.Helper()
				if !nextPrepared() {
					t.Fatal("expected pending owner report")
				}
				ctx, stop := context.WithTimeout(t.Context(), 3*time.Second)
				defer stop()
				for {
					update, ok := updates.Recv(ctx)
					if !ok {
						t.Fatal("owner wait state was not published")
					}
					if update.SessionID == "one" && update.View.Snapshot != nil && update.View.Snapshot.Operational.Get().Activity.Kind == core.ActivityStateCheckingQuota && len(gate.ActiveLabels()) == 0 {
						return
					}
				}
			}
			publish := func(view client.ManagedSessionView) {
				t.Helper()
				publishAndAwaitView(t, remote, "one", view, func(actual client.ManagedSessionView) bool {
					if actual.Connected != view.Connected || actual.Snapshot == nil || view.Snapshot == nil {
						return false
					}
					got, want := actual.Snapshot.Operational.Get(), view.Snapshot.Operational.Get()
					return got.LatestOrdinal == want.LatestOrdinal && reflect.DeepEqual(got.Continuation, want.Continuation) && reflect.DeepEqual(got.BackgroundCommands, want.BackgroundCommands)
				})
			}
			if tc == "assessment-reconnect" {
				disconnected := core.DeepClone(blocked)
				disconnected.Connected = false
				publish(disconnected)
				continuationReceive(t, &updates)
				noPrepared()
			}
			publish(core.DeepClone(blocked))
			if tc == "complete" {
				continuationReceive(t, &updates)
				noPrepared()
				noRequest()
				same := core.DeepClone(blocked)
				same.Snapshot.Operational.Mut().LatestOrdinal++
				publish(same)
				continuationReceive(t, &updates)
				noPrepared()
				continuationFinish(t, remote, cancel, task)
				return
			}
			waitOwnerPending()
			if labels := gate.ActiveLabels(); len(labels) != 0 {
				t.Fatalf("owner wait holds admission: %v", labels)
			}
			noRequest()
			if tc == "owner-stopped" {
				sender.Close()
				continuationReceive(t, &updates)
				noRequest()
				noPrepared()
				continuationFinish(t, remote, cancel, task)
				return
			}
			if tc == "recovery-off-child" {
				permitted.Store(false)
				req, ok := continuationRequest(t, remote, 750*time.Millisecond)
				if !ok {
					t.Fatal("recovery-off fallback waited for a publication or failure backoff")
				}
				if nextPrepared() {
					t.Fatal("answer-only preparation remained pending")
				}
				submit := continuationSubmit(t, req, "recovery-off fallback")
				command, ok := submit.Command.(core.RelayCommandSetQuotaRecovery)
				if !ok || command.Recovery == nil {
					t.Fatalf("command = %#v", submit.Command)
				}
				kind := core.SubagentKindOracle
				recovery := command.Recovery
				if recovery.ResetAtMs != nil || recovery.RetryAtMs != nil ||
					!strings.Contains(recovery.Notice, " Automatic quota recovery is off.") ||
					!strings.HasSuffix(recovery.Notice, childQuotaFallbackAdvice(&kind).English()) {
					t.Fatalf("recovery = %#v", recovery)
				}
				submit.Reply.Send(sessionruntime.ClientSubmitReply{Failure: &client.SubmitFailure{Message: "end isolated recovery-off probe"}})
				continuationReceive(t, &updates)
				continuationFinish(t, remote, cancel, task)
				return
			}
			if tc == "permission-reenabled" {
				permitted.Store(false)
				// A checking update may still be queued from entering the wait.
				// Wait for the service to publish that it dropped the wait.
				for {
					update := continuationReceive(t, &updates)
					if update.View.Snapshot != nil && update.View.Snapshot.Operational.Get().Activity.Kind != core.ActivityStateCheckingQuota {
						break
					}
				}
				noPrepared()
				permitted.Store(true)
				waitOwnerPending()
			}
			now := core.EpochMillis() / 1000
			reset := now + 3600
			duration := int64(5 * 3600)
			zero := uint8(0)
			report := wiretypes.ProfileQuota{ProfileID: "claude", Harness: core.HarnessKindClaude, Windows: []wiretypes.QuotaWindow{{Label: "5H", RemainingPercent: &zero, DurationSeconds: &duration, ResetsAtEpochSeconds: &reset}}, RefreshedAtEpochSeconds: uint64(now)}
			publishReport := func(identity string, report wiretypes.ProfileQuota) {
				held := reports.Lock()
				(*held)["claude"] = accounts.QuotaReportPublication{CacheIdentity: identity, Report: &report}
				copy := core.DeepClone(*held)
				reports.Unlock()
				sender.SendReplace(copy)
			}
			if tc == "input" {
				input := continuationTestView("one", false)
				command := "new-user-request"
				input.Snapshot.Operational.Mut().Continuation.UserCommandID = &command
				publish(input)
				for {
					update := continuationReceive(t, &updates)
					if update.SessionID != "one" || update.View.Snapshot == nil {
						continue
					}
					op := update.View.Snapshot.Operational.Get()
					if op.Continuation.UserCommandID != nil && *op.Continuation.UserCommandID == command && op.Activity.Kind != core.ActivityStateCheckingQuota {
						break
					}
				}
				// Observe the report publication, then a later input-view update
				// processed by the still-running continuation loop.
				reportObserver := feed.Clone()
				defer reportObserver.Close()
				publishReport(identity, report)
				observedCtx, stop := context.WithTimeout(t.Context(), 3*time.Second)
				if err := reportObserver.Changed(observedCtx); err != nil {
					stop()
					t.Fatal(err)
				}
				stop()
				probe := core.DeepClone(input)
				probe.Snapshot.Operational.Mut().LatestOrdinal++
				expectedOrdinal := probe.Snapshot.Operational.Get().LatestOrdinal
				publish(probe)
				for {
					update := continuationReceive(t, &updates)
					if update.SessionID == "one" && update.View.Snapshot != nil && update.View.Snapshot.Operational.Get().LatestOrdinal == expectedOrdinal {
						break
					}
				}
				noRequest()
				cancel()
				if _, err := task.Join(t.Context()); err != nil {
					t.Fatal(err)
				}
				noRequest()
				if err := remote.Shutdown.Shutdown(t.Context()); err != nil {
					t.Fatal(err)
				}
				return
			}
			if tc == "waiting-reconnect" {
				disconnected := core.DeepClone(blocked)
				disconnected.Connected = false
				publish(disconnected)
				continuationReceive(t, &updates)
				publishReport(identity, report)
				noPrepared()
				noRequest()
				reconnected := core.DeepClone(blocked)
				op := reconnected.Snapshot.Operational.Mut()
				op.BackgroundCommands = append(op.BackgroundCommands, core.BackgroundCommand{ID: "still-running", StartedAtMs: 1, Command: "sleep infinity", CanStop: true})
				publish(core.DeepClone(reconnected))
				continuationReceive(t, &updates)
				reconnected.Snapshot.Operational.Mut().LatestOrdinal++
				publish(reconnected)
				continuationReceive(t, &updates)
			}
			if tc == "identity" {
				config.Profiles = maps.Clone(config.Profiles)
				p := config.Profiles["claude"]
				p.Home = filepath.Join(home, "other-account")
				config.Profiles["claude"] = p
				published := withOwner(state, func(owner *runtimeStateOwner) bool {
					prior := owner.configSnapshot.Get()
					old := owner.controller().State
					owner.installController(controller.Controller{Config: config, State: old})
					current := owner.configSnapshot.Get()
					return prior != current && prior.Profiles["claude"].Home == home && current.Profiles["claude"].Home == p.Home
				})
				if !published {
					t.Fatal("profile home change was not published as a new config snapshot")
				}
				catalog.Sync(&config)
				publishReport(identity, report)
				if !nextPrepared() {
					t.Fatal("old account report did not leave new account pending")
				}
				continuationReceive(t, &updates)
				noRequest()
				identity = identityFor(&config)
			}
			if tc == "handoff" {
				holder, err := gate.Enter("bounded daemon control")
				if err != nil {
					t.Fatal(err)
				}
				if gate.TryClose() {
					t.Fatal("control operation did not hold admission")
				}
				continuationReceive(t, &updates)
				holder.Release()
				if !gate.TryClose() {
					t.Fatal("quota wait held handoff")
				}
				continuationFinish(t, remote, cancel, task)
				remote = continuationRemote(t)
				environment.control = remote.Control
				cancellation, cancel = context.WithCancel(t.Context())
				gate = core.NewGate()
				updates, task = spawnWithGate(environment, *remote.Updates, cancellation, gate)
				publish(blocked)
				waitOwnerPending()
			}
			if tc == "failure" {
				report.Windows = nil
				failure := "provider unavailable"
				report.Error = &failure
			}
			publishReport(identity, report)
			for {
				intent, ok, _ := refresh.TryRecv()
				if !ok {
					break
				}
				if _, ok := intent.(quotaRefreshIntentReconcileSources); !ok {
					t.Fatalf("refresh = %#v", intent)
				}
			}
			if nextPrepared() {
				t.Fatal("matching completed report remained pending")
			}
			req, ok := continuationRequest(t, remote, 3*time.Second)
			if !ok {
				t.Fatal("expected quota scheduling")
			}
			submit := continuationSubmit(t, req, "quota scheduling")
			command, ok := submit.Command.(core.RelayCommandSetQuotaRecovery)
			if !ok || command.Recovery == nil {
				t.Fatalf("command = %#v", submit.Command)
			}
			recovery := command.Recovery
			if tc == "failure" {
				if recovery.RetryAtMs != nil || !strings.Contains(recovery.Notice, "No reliable reset time") {
					t.Fatalf("recovery = %#v", recovery)
				}
			} else if recovery.ResetAtMs == nil || *recovery.ResetAtMs != reset*1000 || recovery.RetryAtMs == nil || *recovery.RetryAtMs != (reset+60)*1000 {
				t.Fatalf("recovery = %#v", recovery)
			}
			if tc == "waiting-reconnect" {
				noPrepared()
			}
			submit.Reply.Send(sessionruntime.ClientSubmitReply{Failure: &client.SubmitFailure{Message: "end isolated scheduling probe"}})
			continuationReceive(t, &updates)
			continuationFinish(t, remote, cancel, task)
		})
	}
}
