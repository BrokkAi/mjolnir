// Port of mj-daemon/src/daemon/tests.rs, lines 19096 to 19329 (dmn-t): the
// recovery adoption stream over the HTTP API, its discovery subprocess, the
// destroy advice it gives, and the waits it holds.

package daemon

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/controller"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
)

func TestHTTPAdoptionDeliversFinalFailureForATrackedSession(t *testing.T) {
	if !startupPromptTestStore(t) {
		return
	}
	session := runtimeTestSession("already-adopted", core.DefaultWorkspaceID, core.SessionStateRunning)
	if err := store.SaveSession(&session); err != nil {
		t.Fatal(err)
	}
	api := startTestDashboardHTTPAPI(t, testRuntimeState(t))
	ctx, cancel := context.WithTimeout(t.Context(), 120*time.Second)
	defer cancel()
	t.Cleanup(func() { l10n.Configure("") })
	for _, test := range []struct{ language, want string }{
		{"en", "Mjolnir already has session"},
		{"fr", "Mjolnir a déjà la session"},
	} {
		l10n.Configure(test.language)
		err := api.HTTP.AdoptRecovery(ctx,
			client.RecoveryAdoptionRequest{
				SessionID:    session.ID,
				TargetID:     "unused",
				Profile:      nil,
				Bundle:       nil,
				AllInstances: false,
			},
			func(progress client.RecoveryAdoptionProgress) {
				t.Errorf("tracked session must refuse without progress, got %#v", progress)
			})
		if err == nil || !strings.Contains(errorChainText(err), test.want) {
			t.Fatalf("adopting a tracked session ended with %v, want a refusal that says so", err)
		}
	}
	api.Stop(t)
}

// Hard-won: d5c0c25: a blocked discovery command prevented the adoption connection from observing EOF or drain.
func TestAdoptionDiscoveryStopsItsSubprocessOnDisconnectAndHandoff(t *testing.T) {
	const rootVariable = "MJ_ADOPTION_SCAN_TEST_ROOT"
	const modeVariable = "MJ_ADOPTION_SCAN_MODE"
	rootValue, isChild := os.LookupEnv(rootVariable)
	if !isChild {
		for _, mode := range []string{"disconnect", "handoff"} {
			func() {
				root := t.TempDir()
				bin := filepath.Join(root, "bin")
				if err := os.Mkdir(bin, 0o777); err != nil {
					t.Fatal(err)
				}
				installBlockingStandIn(t, bin, "podman", root)
				path := bin + string(os.PathListSeparator) + os.Getenv("PATH")
				runIsolatedChild(t, targets.NewIsolatedTest(targets.TestName(daemonTestsModule, t.Name())).
					Env(rootVariable, root).
					Env(modeVariable, mode).
					Env("PATH", path).
					IsolatedStore(root))
			}()
		}
		return
	}
	installIsolatedWriter(t)
	root := rootValue
	config := core.DefaultConfig()
	clear(config.Targets)
	blocked, err := core.UnmarshalTargetTemplateJSON([]byte(`{"kind":"local-podman","image":"unused-test-image"}`))
	if err != nil {
		t.Fatal(err)
	}
	config.Targets["blocked"] = blocked
	if err := config.Save(); err != nil {
		t.Fatal(err)
	}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	address := listener.Addr().String()
	api := startTestDashboardHTTPAPIOn(t, testRuntimeState(t), listener)
	body, err := core.SerdeJSON(client.RecoveryAdoptionRequest{
		SessionID:    "missing-orphan",
		TargetID:     "blocked",
		Profile:      nil,
		Bundle:       nil,
		AllInstances: false,
	})
	if err != nil {
		t.Fatal(err)
	}
	request, err := http.NewRequestWithContext(t.Context(), http.MethodPost,
		"http://"+address+"/api/v1/recovery/adopt", bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	request.Header.Set("Authorization", "Bearer direct-test-token")
	request.Header.Set("Content-Type", "application/json")
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		response.Body.Close()
		t.Fatalf("the adoption request was answered %s", response.Status)
	}
	var processes []uint32
	awaitCondition(t, "discovery to reach the real blocking subprocess without blocking EOF supervision", func() bool {
		var started bool
		processes, started = blockingStandInProcesses(t, root)
		return started
	})
	if os.Getenv(modeVariable) == "handoff" {
		core.UpgradeGate().BeginDraining()
		type chunk struct {
			count int
			err   error
		}
		read := make(chan chunk, 1)
		go func() {
			buffer := make([]byte, 4096)
			count, err := response.Body.Read(buffer)
			read <- chunk{count, err}
		}()
		select {
		case line := <-read:
			if line.count != 0 || !errors.Is(line.err, io.EOF) {
				t.Fatalf("handoff must close the adoption stream, read %d bytes and %v", line.count, line.err)
			}
		case <-time.After(30 * time.Second):
			t.Fatal("handoff did not close the adoption stream")
		}
	}
	response.Body.Close()
	if survivor := blockingStandInSurvivor(processes, 30*time.Second); survivor != 0 {
		t.Fatalf("the discovery subprocess's process %d survived cancellation", survivor)
	}
	orphan, err := store.ReadDurableSessionRecord("missing-orphan")
	if err != nil {
		t.Fatal(err)
	}
	if orphan != nil {
		t.Fatalf("the adoption installed a record: %+v", orphan)
	}
	api.Stop(t)
}

// Hard-won: 1f0ee89: a retry's orphan-destroy command could not reach its tracked worker.
func TestAdoptionDestroyAdviceFollowsDurableWorkerOwnership(t *testing.T) {
	const child = "MJ_ADOPTION_ADVICE_CHILD"
	if _, isChild := os.LookupEnv(child); !isChild {
		root := t.TempDir()
		runIsolatedChild(t, targets.NewIsolatedTest(targets.TestName(daemonTestsModule, t.Name())).
			Env(child, "1").
			Env("MJ_INSTANCE", "adoption-advice-test").
			IsolatedStore(root))
		return
	}
	installIsolatedWriter(t)
	record := runtimeTestSession("owned-adoption", core.DefaultWorkspaceID, core.SessionStateDisconnected)
	record.NativeSessionID = nil
	record.TargetTemplateID = "bare"
	record.Target = core.TargetLocatorLocalBare{WorkerRoot: core.LocalPathFixture("/workers/" + record.ID)}
	if err := store.SaveSession(&record); err != nil {
		t.Fatal(err)
	}
	advice := func(resource *string) string {
		t.Helper()
		command, err := controller.AdoptionDestroyCommand(record.ID, "bare", resource, true)
		if err != nil {
			t.Fatal(err)
		}
		return command
	}
	if got, want := advice(nil), "mj --instance 'adoption-advice-test' destroy --session 'owned-adoption'"; got != want {
		t.Fatalf("advice for an owned session = %q, want %q", got, want)
	}
	// The row alone is not ownership: a lost session without a locator remains an orphan.
	record.State = core.SessionStateLost
	record.Target = nil
	if err := store.SaveSession(&record); err != nil {
		t.Fatal(err)
	}
	if got, want := advice(nil), "mj --instance 'adoption-advice-test' recover destroy --session 'owned-adoption' --target 'bare' --confirm 'owned-adoption' --all-instances"; got != want {
		t.Fatalf("advice for an orphan = %q, want %q", got, want)
	}
	// The session owns only the container it names. While one container's
	// adoption waits, another adoption can save the session with the other.
	waiting, adopted := "mj-waiting", "mj-adopted"
	record.State = core.SessionStateDisconnected
	record.Target = core.TargetLocatorLocalPodman{ContainerID: adopted, WorkspaceStorage: core.PodmanWorkspaceLocatorContainerLayer{}}
	if err := store.SaveSession(&record); err != nil {
		t.Fatal(err)
	}
	if got, want := advice(&waiting), "mj --instance 'adoption-advice-test' recover destroy --session 'owned-adoption' --target 'bare' --confirm 'owned-adoption' --resource 'mj-waiting' --all-instances"; got != want {
		t.Fatalf("advice for the container the session does not name = %q, want %q", got, want)
	}
	if got, want := advice(&adopted), "mj --instance 'adoption-advice-test' destroy --session 'owned-adoption'"; got != want {
		t.Fatalf("advice for the container the session names = %q, want %q", got, want)
	}
}

// Hard-won: b370417: concurrent adoption waits exhausted the daemon blocking pool.
//
// Rust builds a runtime with one blocking thread and shows that three waits
// do not hold it. Go's blocking work is a goroutine each (core.SpawnBlocking)
// with no pool to exhaust, so the bound itself cannot be set; what holds, and
// what this checks with the same assertions, is that several long adoption
// waits all enter their wait together and leave blocking work free to run and
// finish, and that releasing them ends each wait without an error.
func TestAdoptionWaitsLeaveTheBlockingPoolAvailable(t *testing.T) {
	release := make(chan struct{})
	var waits []*core.JoinHandle[async.Result[struct{}]]
	releaseWaits := func() {
		select {
		case <-release:
		default:
			close(release)
		}
	}
	defer releaseWaits()
	for range 3 {
		entered := make(chan struct{})
		waits = append(waits, spawnAdoptionOperation(func(ctx context.Context) (struct{}, error) {
			close(entered)
			<-release
			return struct{}{}, nil
		}))
		// Make every operation enter its wait before asking for the next.
		// Releasing below also ends the waits if the regression returns.
		select {
		case <-entered:
		case <-time.After(30 * time.Second):
			releaseWaits()
			for _, wait := range waits {
				_, _ = wait.Join(context.Background())
			}
			t.Fatal("adoption waits occupied the blocking pool")
		}
	}
	progressCtx, stopProgress := context.WithTimeout(t.Context(), 30*time.Second)
	progress, progressErr := core.SpawnBlocking(func() int { return 42 }).Join(progressCtx)
	stopProgress()
	releaseWaits()
	for _, wait := range waits {
		result, err := wait.Join(context.Background())
		if err != nil {
			t.Fatalf("an adoption wait panicked: %v", err)
		}
		if result.Err != nil {
			t.Fatalf("an adoption wait failed: %v", result.Err)
		}
	}
	if progressErr != nil {
		t.Fatalf("blocking pool remains available for controller loads and progress: %v", progressErr)
	}
	if progress != 42 {
		t.Fatalf("blocking work returned %d, want 42", progress)
	}
}

// A failed reattachment must wait for admission before recording its failure.
// That wait is independent of the live worker's blockers and destroy advice.
func TestHTTPAdoptionReportsAdmissionWaitWithoutDestroyAdvice(t *testing.T) {
	if !startupPromptTestStore(t) {
		return
	}
	session := runtimeTestSession("0123456789abcdef0123456789abcdef", core.DefaultWorkspaceID, core.SessionStateDisconnected)
	session.Target = core.TargetLocatorLocalBare{WorkerRoot: filepath.Join(t.TempDir(), session.ID)}
	if err := store.SaveSession(&session); err != nil {
		t.Fatal(err)
	}
	state := testRuntimeState(t)
	api := startTestDashboardHTTPAPI(t, state)
	defer api.Stop(t)
	holder, refusal := state.sessionGate().TryStart(session.ID, core.BackgroundWorkDelegationDelivery)
	if refusal != nil {
		t.Fatal(refusal)
	}
	defer holder.Release()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	var waits int
	err := api.HTTP.AdoptRecovery(ctx, client.RecoveryAdoptionRequest{
		SessionID: session.ID, TargetID: session.TargetTemplateID,
	}, func(progress client.RecoveryAdoptionProgress) {
		wait, ok := progress.(client.RecoveryAdoptionProgressWaiting)
		if !ok || wait.DestroyCommand != nil || len(wait.Blockers) != 1 || wait.Blockers[0] != "delegation delivery to stop" {
			t.Errorf("unexpected admission progress: %#v", progress)
		}
		waits++
		holder.Release()
	})
	if waits != 1 || err == nil || ctx.Err() != nil {
		t.Fatalf("want one wait before reattachment fails, got %d waits and %v", waits, err)
	}
}
