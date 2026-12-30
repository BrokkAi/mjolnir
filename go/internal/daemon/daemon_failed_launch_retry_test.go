//go:build unix

package daemon

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/controller"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/server"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"golang.org/x/sys/unix"
)

func TestFailedLaunchRetryRedirectedCleanup(t *testing.T)  { checkRetryCleanup(t, true, "success") }
func TestFailedLaunchRetrySameMachineCleanup(t *testing.T) { checkRetryCleanup(t, false, "success") }
func TestFailedLaunchRetryCancelledCleanup(t *testing.T)   { checkRetryCleanup(t, true, "cancel") }
func TestFailedLaunchRetryFailedCleanup(t *testing.T)      { checkRetryCleanup(t, true, "fail") }

func checkRetryCleanup(t *testing.T, redirected bool, outcome string) {
	t.Helper()
	if !inIsolatedParkedTest(t) {
		return
	}
	supplyLaunchWorker(t)
	const id = "11111111111111111111111111111111"
	session := runtimeTestSession(id, core.DefaultWorkspaceID, core.SessionStateStartupCleanup)
	f := placeOnSSHGateway(t, core.SshConnection{Host: "gateway"}, core.SshConnection{Host: "alias"}, true, session)
	original := sshPlacementUsage().MachineFingerprint
	destination := original
	if redirected {
		redirectSSHGateway(t, f)
		destination = strings.Repeat("b", 64)
	}
	group := "first-prompt"
	step, err := core.SerdeJSON(store.StartupStepApiPrompt{Text: "try this"})
	resumeMust(t, err)
	_, err = store.EnqueueStartupDeliveries([]store.StartupDelivery{{SessionID: id, CommandID: group, GroupID: &group, StepJSON: string(step)}})
	resumeMust(t, err)
	resumeMust(t, store.FailStartupGroup(id, group, "failed launch"))

	// Block the first remote cleanup command on a pipe. Keep the reader
	// open in the test so cancellation can never strand the writer.
	bin := t.TempDir()
	pipe := filepath.Join(bin, "release")
	resumeMust(t, unix.Mkfifo(pipe, 0600))
	release, err := os.OpenFile(pipe, os.O_RDWR, 0)
	resumeMust(t, err)
	defer release.Close()
	core.SetSSHConnectionSharingForTest(&core.SshSharingForTest{Kind: core.SshSharingForTestDisabled})
	defer core.SetSSHConnectionSharingForTest(nil)
	core.InstallFakeCommand(bin, "ssh", `
root=${0%/*}
if [ ! -e "$root/entered" ]; then
  : > "$root/entered"
  read -r answer < "$root/release"
fi
if [ -e "$root/fail" ]; then echo 'cleanup refused' >&2; exit 1; fi
case "$*" in
  *'container ls'*'json'*) echo '[]' ;;
esac
exit 0
`)
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	if outcome == "fail" {
		resumeMust(t, os.WriteFile(filepath.Join(bin, "fail"), nil, 0600))
	}
	// Stop at the first post-acceptance load so the test can check the
	// durable handoff without provisioning another container.
	state := f.state
	handoff := make(chan struct{})
	inspected := make(chan struct{})
	ctx, cancel := context.WithTimeout(t.Context(), daemonTestWait)
	defer cancel()
	state.controllerLoader = func() (controller.Controller, error) {
		loaded, err := controller.ControllerLoad()
		if err == nil {
			current := loaded.State.Sessions.GetShared(id)
			if current != nil && current.State == core.SessionStateProvisioning && current.Target == nil {
				select {
				case handoff <- struct{}{}:
					<-inspected
				case <-inspected:
				}
				return controller.Controller{}, errors.New("stop after retry acceptance")
			}
		}
		return loaded, err
	}
	logs := captureLifecycleLogs(t)
	control := NewLifecycleControl()
	done := make(chan struct{})
	var accepted, finished error
	go func() {
		defer close(done)
		started, err := state.startResumeSession(ctx, resumeRequest(id, session.WorkspaceID, "codex", "gateway"), control)
		if err != nil {
			accepted, finished = err, err
			return
		}
		_, accepted = started.confirmAcceptance(ctx)
		_, finished = waitStartedLifecycle(ctx, started)
	}()
	defer func() {
		control.interrupt()
		if _, err := release.WriteString("stop\n"); err != nil {
			t.Error(err)
		}
		select {
		case <-done:
		case <-ctx.Done():
			t.Error("retry did not stop")
		}
	}()
	releaseHandoff := sync.OnceFunc(func() { close(inspected) })
	defer releaseHandoff()
	pollDaemonTest(t, daemonTestWait, "remote cleanup", func() bool {
		select {
		case <-done:
			t.Fatalf("retry ended before cleanup: %v, %v", accepted, finished)
		default:
		}
		_, err := os.Stat(filepath.Join(bin, "entered"))
		return err == nil
	})
	checkPending := func() {
		t.Helper()
		record := resumeDurableRecord(t, id)
		intents, err := store.LoadSessionCreateIntents()
		resumeMust(t, err)
		steps, err := store.LoadLatestStartupGroup(id)
		resumeMust(t, err)
		if record == nil || record.State != core.SessionStateStartupCleanup || record.Target == nil || record.TargetRuntime == nil || record.TargetRuntime.MachineFingerprint != original || len(intents) != 0 || len(steps) != 1 || steps[0].Phase != "failed" || steps[0].StepJSON != string(step) {
			t.Errorf("cleanup lost its original placement or prompt before acceptance: record=%+v intents=%v steps=%v", record, intents, steps)
		}
	}
	checkPending()
	if got := state.containerCapacityReservations()[id].placement.MachineFingerprint; got != destination {
		t.Errorf("retry reserved %q, want %q", got, destination)
	}
	requireSSHOvercommitRefusal(t, state, "gateway")
	if !redirected {
		small, err := state.admitContainerLaunch(ctx, containerLaunch{targetID: "alias", allocation: container(1, 4<<30)})
		resumeMust(t, err)
		small.Drop()
	}
	requireSSHOvercommitRefusal(t, state, "alias")
	if outcome == "cancel" {
		if !control.RequestCancel("cancel during cleanup") {
			t.Fatal("retry refused cancellation")
		}
	} else {
		_, err = release.WriteString("continue\n")
		resumeMust(t, err)
	}
	if outcome == "success" {
		select {
		case <-handoff:
		case <-done:
			t.Fatalf("retry ended before handoff: %v, %v", accepted, finished)
		case <-ctx.Done():
			t.Fatal("retry did not reach handoff")
		}
		record := resumeDurableRecord(t, id)
		if record == nil || record.State != core.SessionStateProvisioning || record.Target != nil || record.TargetRuntime == nil || record.TargetRuntime.MachineFingerprint != destination {
			t.Fatalf("expected accepted retry on %s, got %+v", destination, record)
		}
		intents, err := store.LoadSessionCreateIntents()
		resumeMust(t, err)
		if len(intents) != 1 {
			t.Fatalf("accepted retry has %d create intents", len(intents))
		}
		requireSSHOvercommitRefusal(t, state, "gateway")
		if redirected {
			available, err := state.admitContainerLaunch(ctx, containerLaunch{targetID: "alias", allocation: container(2, 24<<30)})
			resumeMust(t, err)
			available.Drop()
		}
	}
	releaseHandoff()
	select {
	case <-done:
	case <-ctx.Done():
		t.Fatal("retry did not finish")
	}
	if len(state.containerCapacityReservations()) != 0 {
		t.Fatal("retry leaked its reservation")
	}
	if outcome != "success" {
		if accepted == nil || finished == nil {
			t.Errorf("cleanup %s: acceptance=%v result=%v", outcome, accepted, finished)
		}
		if outcome == "fail" {
			failure := phoneActionFailureOf(accepted)
			failure.log(71, &session.ID)
			got := failure.outcome(actionReference(71))
			const want = "Cleanup after the failed launch did not finish. Mjolnir will retry it automatically."
			if refused, ok := got.(server.ActionOutcomeRefused); !ok || refused.Refusal.Message() != want || failure.loggedReference != "" {
				t.Errorf("want cleanup refusal without reference, got %#v with reference %q", got, failure.loggedReference)
			}
			if strings.Contains(logs.String(), "level=ERROR") {
				t.Errorf("retryable cleanup logged an ERROR:\n%s", logs.String())
			}
		}
		checkPending()
		requireSSHGatewaySpace(t, state)
		requireSSHOvercommitRefusal(t, state, "alias")
		return
	}
	resumeMust(t, accepted)
}
