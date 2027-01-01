// The `#[cfg(test)]` items and tests of mj-controller/src/controller/environment.rs.

package controller

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
	"github.com/BrokkAi/mjolnir/go/internal/workerstaging"
)

// retireSessionEnvironment is the `#[cfg(test)]` retire_session_environment.
func retireSessionEnvironment(ctx context.Context, session *core.SessionRecord, config *core.Config, executor core.CommandExecutor, branch BranchDisposition) error {
	return retireSessionEnvironmentWithClonePrerequisite(ctx, session, config, executor, branch, cloneRetirementPrerequisiteNone)
}

// cleanupUnstartedCheckout rolls back a checkout created during preparation,
// before any worker could receive it. This explicit authority is only for
// that construction path (`#[cfg(test)]` cleanup_unstarted_checkout).
func cleanupUnstartedCheckout(executor core.CommandExecutor, checkout *core.ManagedWorktree, branch BranchDisposition) error {
	authority := checkoutRemoval{checkout: checkout, retirement: nil}
	return cleanupManagedWorktree(&authority, executor, checkout, branch)
}

// retireCheckoutForTest is the `#[cfg(test)]` retire_checkout_for_test.
func retireCheckoutForTest(executor core.CommandExecutor, checkout *core.ManagedWorktree, prerequisite cloneRetirementPrerequisite) error {
	authority := checkoutRemoval{checkout: checkout, retirement: nil}
	return retireManagedWorktree(&authority, executor, checkout, prerequisite)
}

// testBarrier is Rust's `std::sync::Barrier`: wait returns once the given
// number of callers are waiting, and the barrier is then reusable.
type testBarrier struct {
	mu      sync.Mutex
	parties int
	waiting int
	release chan struct{}
}

func newTestBarrier(parties int) *testBarrier {
	return &testBarrier{parties: parties, release: make(chan struct{})}
}

func (b *testBarrier) wait() {
	b.mu.Lock()
	b.waiting++
	if b.waiting == b.parties {
		b.waiting = 0
		close(b.release)
		b.release = make(chan struct{})
		b.mu.Unlock()
		return
	}
	release := b.release
	b.mu.Unlock()
	<-release
}

// controlledExecutor is the tests' `ControlledExecutor`: it records each
// command's purpose, can hold every worker stop at a barrier, and fails
// stops on request.
type controlledExecutor struct {
	ctlTestExecutor
	waiting     chan struct{}
	mu          sync.Mutex
	operations  []string
	stopBarrier *testBarrier
	failStops   atomic.Bool
}

func newControlledExecutor(stopBarrier *testBarrier, failStops bool) *controlledExecutor {
	executor := &controlledExecutor{
		// Rust's channel is unbounded and its receiver is often dropped.
		waiting:     make(chan struct{}, 64),
		stopBarrier: stopBarrier,
	}
	executor.failStops.Store(failStops)
	executor.execute = executor.run
	executor.notice = func(notice string) {
		if strings.HasPrefix(notice, "Waiting for ") {
			select {
			case executor.waiting <- struct{}{}:
			default:
				panic("the waiting channel is full")
			}
		}
	}
	return executor
}

func (e *controlledExecutor) run(command *core.CommandSpec) (core.CommandOutput, error) {
	e.mu.Lock()
	e.operations = append(e.operations, command.Purpose)
	e.mu.Unlock()
	if command.Purpose == "probe retained target before Restart" && e.failStops.Load() {
		return core.CommandOutput{Status: 255, Stdout: []byte{}, Stderr: []byte{}}, nil
	}
	if command.Purpose == "kill retired Mjolnir worker daemon" {
		if e.stopBarrier != nil {
			e.stopBarrier.wait()
		}
		if e.failStops.Load() {
			return core.CommandOutput{}, errors.New("injected stop failure")
		}
	} else if strings.Contains(command.Purpose, "remove exact") {
		for _, arg := range command.Args {
			if strings.Contains(arg, "worker stop --root") {
				panic("reclamation must not repeat worker stopping")
			}
		}
	}
	return core.CommandOutput{Status: 0, Stdout: []byte{}, Stderr: []byte{}}, nil
}

func (e *controlledExecutor) recorded() []string {
	e.mu.Lock()
	defer e.mu.Unlock()
	return slices.Clone(e.operations)
}

func (e *controlledExecutor) clearRecorded() {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.operations = nil
}

// tomlBasicString is `toml::Value::String(text).to_string()` for a path.
func tomlBasicString(text string) string {
	return strconv.Quote(text)
}

// isolateConfigDirectory keeps a test that reads the EC2 records directory
// away from the default instance's configuration.
func isolateConfigDirectory(t *testing.T) {
	t.Helper()
	t.Setenv("MJ_CONFIG_DIR", t.TempDir())
}

const boxConfig = "version = 1\n[machines.box]\nkind = \"ssh\"\nhost = \"box.example.test\"\n[targets.box]\nkind = \"bare\"\nmachine = \"box\"\n"

// boxSession is the checkpoint session placed on the `box` SSH machine.
func boxSession(t *testing.T) core.SessionRecord {
	t.Helper()
	session := store.CheckpointTestSession("11111111111111111111111111111111")
	session.TargetTemplateID = "box"
	machine, err := core.NewMachineID("box")
	requireNoError(t, err)
	session.MachineID = &machine
	session.Target = core.TargetLocatorSshBare{
		Host:      "box.example.test",
		Workspace: "/workspace/" + session.ID,
		WorkerID:  nil,
	}
	return session
}

func setBoxHost(t *testing.T, controller *Controller, machine core.MachineID, host string) {
	t.Helper()
	ssh, ok := controller.Config.Machines[machine].(core.MachineSsh)
	if !ok {
		t.Fatal("expected SSH machine")
	}
	ssh.SSH.Host = host
	controller.Config.Machines[machine] = ssh
}

// A destination default (bundle or target configured, ahead of the
// remembered row) is clamped to the destination host's latest totals when
// a reading is available, exactly as a new launch on that target is;
// without a reading it stays unclamped.
func TestDefaultContainerAllocationClampsTheDefaultToHostTotals(t *testing.T) {
	size := func(cpus, memoryGiB uint64) core.HostContainerSize {
		return core.HostContainerSize{Cpus: cpus, MemoryBytes: memoryGiB << 30}
	}
	containerOf := func(allocation core.SessionResourceAllocation) core.SessionResourceAllocationContainer {
		t.Helper()
		container, ok := allocation.(core.SessionResourceAllocationContainer)
		if !ok {
			t.Fatalf("allocation = %#v, want a container allocation", allocation)
		}
		return container
	}
	state := core.NewStateState()
	remembered := size(6, 64)
	state.ContainerSizes.Insert("local", remembered)

	plain, err := core.UnmarshalTargetTemplateJSON([]byte(`{"kind":"local-podman"}`))
	requireNoError(t, err)
	configured, err := core.UnmarshalTargetTemplateJSON([]byte(`{"kind":"local-podman","cpus":"16","memory":"32g"}`))
	requireNoError(t, err)
	bundle := size(24, 96)
	limits := size(4, 48)

	// The bundle default asks for more than the smaller destination host
	// has: clamped to its totals, not refused at admission.
	if got := containerOf(DefaultContainerAllocation(&state, plain, &bundle, &limits)); got != (core.SessionResourceAllocationContainer{Cpus: 4, MemoryBytes: 48 << 30}) {
		t.Fatalf("bundle clamped = %+v, want 4 CPUs / 48 GiB", got)
	}
	// No reading yet: the bundle default stands unclamped.
	if got := containerOf(DefaultContainerAllocation(&state, plain, &bundle, nil)); got != (core.SessionResourceAllocationContainer{Cpus: 24, MemoryBytes: 96 << 30}) {
		t.Fatalf("bundle without limits = %+v, want 24 CPUs / 96 GiB", got)
	}
	// The target's configured size clamps the same way, ahead of the
	// remembered row on the same host.
	smallHost := size(8, 16)
	if got := containerOf(DefaultContainerAllocation(&state, configured, nil, &smallHost)); got != (core.SessionResourceAllocationContainer{Cpus: 8, MemoryBytes: 16 << 30}) {
		t.Fatalf("target clamped = %+v, want 8 CPUs / 16 GiB", got)
	}
	if got := DefaultContainerAllocation(&state, core.TargetTemplateLocalBare{}, &bundle, &limits); got != nil {
		t.Fatalf("bare target allocation = %#v, want nil", got)
	}
}

func TestRemovedHostConfigControlsResumeClassification(t *testing.T) {
	isolateConfigDirectory(t)
	directory := t.TempDir()
	path := filepath.Join(directory, "config.toml")
	requireNoError(t, os.WriteFile(path, []byte(boxConfig), 0o666))
	config, err := core.ConfigLoadFrom(path)
	requireNoError(t, err)
	session := boxSession(t)
	controller := &Controller{Config: config}
	controller.State.Sessions.Insert(session.ID, session)
	executor := newControlledExecutor(nil, false)
	noLongerConfigured := func() bool {
		return core.PlacementNoLongerConfigured(session.Target, session.MachineID, session.TargetRuntime, &controller.Config)
	}
	if noLongerConfigured() {
		t.Fatal("a configured host was treated as removed")
	}
	setBoxHost(t, controller, *session.MachineID, "new.example.test")
	if noLongerConfigured() {
		t.Fatal("a host that changed its address was treated as removed")
	}
	setBoxHost(t, controller, *session.MachineID, "box.example.test")
	clear(controller.Config.Targets)
	if noLongerConfigured() {
		t.Fatal("removing the target template removed the host")
	}
	executor.failStops.Store(true)
	if _, unknown := classifyResumeEnvironment(context.Background(), controller, session.ID, executor).(resumeEnvironmentUnknown); !unknown {
		t.Fatal("an unreachable host was not left unknown")
	}
	executor.clearRecorded()
	machine := controller.Config.Machines[*session.MachineID]
	delete(controller.Config.Machines, *session.MachineID)
	renamed, err := core.NewMachineID("renamed")
	requireNoError(t, err)
	controller.Config.Machines[renamed] = machine
	if noLongerConfigured() {
		t.Fatal("a renamed machine was treated as removed")
	}
	clear(controller.Config.Machines)
	clear(controller.Config.Targets)
	ec2 := core.TargetLocatorAwsEc2{InstanceID: "i-0123456789abcdef0", Address: nil}
	if !core.PlacementNoLongerConfigured(ec2, session.MachineID, session.TargetRuntime, &controller.Config) {
		t.Fatal("an EC2 host without a configured machine was kept")
	}
	session.MachineID = nil
	if noLongerConfigured() {
		t.Fatal("a placement without a machine identity proved removal")
	}
	requireNoError(t, os.WriteFile(path, []byte("invalid = ["), 0o666))
	if _, err := core.ConfigLoadFrom(path); err == nil {
		t.Fatal("an invalid configuration loaded")
	}
}

// awsFake serves EC2 and STS Query protocol responses while SSH remains unreachable.
func awsFake(t *testing.T, response *string) *ctlTestExecutor {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		w.Header().Set("Content-Type", "text/xml")
		if r.Form.Get("Action") == "GetCallerIdentity" {
			account := "123"
			if response != nil && *response == "wrong-account" {
				account = "999"
			}
			_, _ = fmt.Fprintf(w, `<GetCallerIdentityResponse><GetCallerIdentityResult><Account>%s</Account></GetCallerIdentityResult></GetCallerIdentityResponse>`, account)
			return
		}
		if response == nil {
			w.WriteHeader(http.StatusForbidden)
			_, _ = fmt.Fprint(w, `<Response><Errors><Error><Code>AccessDenied</Code></Error></Errors></Response>`)
			return
		}
		if *response == "aged-out" || *response == "wrong-account" {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = fmt.Fprint(w, `<Response><Errors><Error><Code>InvalidInstanceID.NotFound</Code></Error></Errors></Response>`)
			return
		}
		_, _ = fmt.Fprintf(w, `<DescribeInstancesResponse><reservationSet><item><instancesSet><item><instanceId>i-test</instanceId><instanceState><name>%s</name></instanceState></item></instancesSet></item></reservationSet></DescribeInstancesResponse>`, *response)
	}))
	t.Cleanup(server.Close)
	t.Setenv("AWS_ENDPOINT_URL", server.URL)
	t.Setenv("AWS_ACCESS_KEY_ID", "test")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "test")
	t.Setenv("AWS_MAX_ATTEMPTS", "1")
	return &ctlTestExecutor{execute: func(*core.CommandSpec) (core.CommandOutput, error) {
		return core.CommandOutput{Status: 255}, nil
	}}
}

func TestUnreachableEc2ResumeUsesAwsFinalStateAndPreservesUnknown(t *testing.T) {
	isolateConfigDirectory(t)
	directory := t.TempDir()
	path := filepath.Join(directory, "config.toml")
	requireNoError(t, os.WriteFile(path, []byte(boxConfig), 0o666))
	session := boxSession(t)
	config, err := core.ConfigLoadFrom(path)
	requireNoError(t, err)
	controller := &Controller{Config: config}
	controller.State.Sessions.Insert(session.ID, session)
	lookup := func(*core.TargetsTargetLocator) (core.Ec2InstanceRef, bool) {
		account := "123"
		return core.Ec2InstanceRef{
			InstanceID: "i-test",
			Region:     "us-east-1",
			Account:    &account,
			AwsProfile: nil,
		}, true
	}
	ctx := context.Background()
	for _, state := range []string{"terminated", "aged-out"} {
		result := classifyResumeEnvironmentWithEC2Lookup(ctx, controller, session.ID, awsFake(t, &state), lookup)
		if unknown, ok := result.(resumeEnvironmentUnknown); ok {
			t.Fatalf("%s: %v", state, unknown.value)
		}
		if _, absent := result.(resumeEnvironmentAbsent); !absent {
			t.Fatalf("%s: %#v", state, result)
		}
	}
	shuttingDown := "shutting-down"
	result := classifyResumeEnvironmentWithEC2Lookup(ctx, controller, session.ID, awsFake(t, &shuttingDown), lookup)
	if unknown, ok := result.(resumeEnvironmentUnknown); !ok || !strings.Contains(unknown.value.Error(), "still shutting down; retry shortly") {
		t.Fatalf("%#v", result)
	}
	running, stopped, wrongAccount := "running", "stopped", "wrong-account"
	for _, state := range []*string{nil, &running, &stopped, &wrongAccount} {
		result := classifyResumeEnvironmentWithEC2Lookup(ctx, controller, session.ID, awsFake(t, state), lookup)
		if _, unknown := result.(resumeEnvironmentUnknown); !unknown {
			t.Fatalf("%v: %#v", state, result)
		}
	}
}

// olderMovePreparation is the tests' deny_unknown_fields reader of the
// MovePreparation an older client knows.
func decodeOlderMovePreparation(data []byte) error {
	required := []string{
		"selection", "source_profile_id", "source_target_template_id", "cross_harness",
		"active", "queued_commands", "fingerprint", "operation_id",
	}
	var members map[string]json.RawMessage
	if err := json.Unmarshal(data, &members); err != nil {
		return err
	}
	for _, name := range required {
		if _, ok := members[name]; !ok {
			return fmt.Errorf("missing field `%s`", name)
		}
	}
	type olderWire struct {
		ContainerUpgrade       json.RawMessage `json:"container_upgrade"`
		DestinationChecks      json.RawMessage `json:"destination_checks"`
		RoutePreview           json.RawMessage `json:"route_preview"`
		SuspendPreflight       json.RawMessage `json:"suspend_preflight"`
		SkipKeepSizes          json.RawMessage `json:"skip_keep_sizes"`
		SourceUnavailable      json.RawMessage `json:"source_unavailable"`
		InPlace                json.RawMessage `json:"in_place"`
		StopsSubagents         json.RawMessage `json:"stops_subagents"`
		Conversion             json.RawMessage `json:"conversion"`
		Selection              json.RawMessage `json:"selection"`
		SizedByDestination     json.RawMessage `json:"sized_by_destination_default"`
		SourceProfileID        string          `json:"source_profile_id"`
		SourceTargetTemplateID string          `json:"source_target_template_id"`
		CrossHarness           bool            `json:"cross_harness"`
		Active                 bool            `json:"active"`
		QueuedCommands         json.RawMessage `json:"queued_commands"`
		LockedQueue            json.RawMessage `json:"locked_queue"`
		Fingerprint            string          `json:"fingerprint"`
		OperationID            string          `json:"operation_id"`
	}
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	var wire olderWire
	return decoder.Decode(&wire)
}

func TestMovePreparationWireOmitsRecoveryFieldForOlderClients(t *testing.T) {
	var ordinary core.MovePreparation
	requireNoError(t, json.Unmarshal([]byte(`{
		"selection": {"session_id":"session-1", "profile_id":"p1", "target_template_id":"t1", "additional_mounts":null, "resource_allocation":null},
		"source_profile_id":"p1", "source_target_template_id":"t1", "cross_harness":false,
		"active":false, "queued_commands":[], "fingerprint":"f", "operation_id":"m"
	}`), &ordinary))
	oldWire, err := core.SerdeJSON(ordinary)
	requireNoError(t, err)
	requireNoError(t, decodeOlderMovePreparation(oldWire))
	var roundTripped core.MovePreparation
	requireNoError(t, json.Unmarshal(oldWire, &roundTripped))
	unreadable := ordinary
	unreadable.SkipKeepSizes = []core.SkipKeepSize{{Path: "cache", Bytes: 1}}
	unreadable.SuspendPreflight = &core.SuspendPreflight{
		KeepSizeGaps: core.KeepSizeGaps{KeepDirBytesIncomplete: true, IncompleteSkipKeepPaths: []string{"cache"}},
		DryRun:       &core.DryRunEstimate{},
	}
	unreadableWire, err := core.SerdeJSON(unreadable)
	requireNoError(t, err)
	requireNoError(t, decodeOlderMovePreparation(unreadableWire))
	if !reflect.DeepEqual(roundTripped, ordinary) {
		t.Fatalf("%+v != %+v", roundTripped, ordinary)
	}
	recovery := ordinary
	recovery.SourceRecovery = &core.MoveRecoveryNotice{
		CreatedAt:      "2026-12-04T12:00:00Z",
		LiveCheckpoint: true,
	}
	recoveryWire, err := core.SerdeJSON(recovery)
	requireNoError(t, err)
	if decodeOlderMovePreparation(recoveryWire) == nil {
		t.Fatal("an older client accepted the recovery field")
	}
	var decoded core.MovePreparation
	requireNoError(t, json.Unmarshal(recoveryWire, &decoded))
	if !reflect.DeepEqual(decoded, recovery) {
		t.Fatalf("%+v != %+v", decoded, recovery)
	}
	carried := ordinary
	carried.CarriedCommands = []core.MaterializedQueuedPrompt{{CommandID: "P", Kind: core.QueuedCommandKindPrompt{}, Content: []any{}, QueuedAtMs: 1}}
	carriedWire, err := core.SerdeJSON(carried)
	requireNoError(t, err)
	if decodeOlderMovePreparation(carriedWire) == nil {
		t.Fatal("an older client accepted the carried commands")
	}
	decoded = core.MovePreparation{}
	requireNoError(t, json.Unmarshal(carriedWire, &decoded))
	if !reflect.DeepEqual(decoded, carried) {
		t.Fatalf("%+v != %+v", decoded, carried)
	}
}

func TestRunningMissingContainerIsDistinctFromADisconnectedWorker(t *testing.T) {
	const id = "0123456789abcdef0123456789abcdef"
	c := StoppedPodmanCleanupController(id)
	c.State.Sessions.IndexMut(id).State = core.SessionStateRunning
	classified, err := ClassifyTargetLoss(&c, id, podmanLossProbe(t, core.CommandOutput{Stdout: []byte("[]")}))
	requireNoError(t, err)
	if _, ok := classified.(TargetLossClassificationMissing); !ok {
		t.Fatalf("%#v", classified)
	}
	classified, err = ClassifyTargetLoss(&c, id, podmanLossProbe(t, podmanListing(t, id, id, "running")))
	requireNoError(t, err)
	if _, ok := classified.(TargetLossClassificationReachable); !ok {
		t.Fatalf("%#v", classified)
	}
}

func TestClassifyTargetLossRejectsForeignContainerWithSameName(t *testing.T) {
	const id = "0123456789abcdef0123456789abcdef"
	c := StoppedPodmanCleanupController(id)
	classification, err := ClassifyTargetLoss(&c, id, podmanLossProbe(t, podmanListing(t, id, "fedcba9876543210fedcba9876543210", "running")))
	if !errors.Is(err, targets.ErrContainerOwnerMismatch) || !strings.Contains(err.Error(), "another session") || classification != nil {
		t.Fatalf("foreign container classified as %T, err = %v, want unknown with an ownership error", classification, err)
	}
}

const fixtureEngineID = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

func podmanListing(t *testing.T, id, owner, state string) core.CommandOutput {
	t.Helper()
	return podmanListingWithID(t, id, owner, state, fixtureEngineID)
}

func podmanListingWithID(t *testing.T, id, owner, state, engineID string) core.CommandOutput {
	t.Helper()
	name, err := core.ResourceName(id)
	requireNoError(t, err)
	return core.CommandOutput{Stdout: fmt.Appendf(nil, `[{"ID":%q,"Names":[%q],"Labels":{%q:"true",%q:%q},"State":%q}]`, engineID, name, core.ManagedLabel, core.SessionLabel, owner, state)}
}

func recoveryInspect(t *testing.T, id, owner, status string) core.CommandOutput {
	t.Helper()
	name, err := core.ResourceName(id)
	requireNoError(t, err)
	return core.CommandOutput{Stdout: fmt.Appendf(nil, `[{"Id":%q,"Name":%q,"Config":{"Labels":{%q:"true",%q:%q}},"State":{"Status":%q}}]`, fixtureEngineID, "/"+name, core.ManagedLabel, core.SessionLabel, owner, status)}
}

func dockerListing(t *testing.T, id string) core.CommandOutput {
	t.Helper()
	name, err := core.ResourceName(id)
	requireNoError(t, err)
	return core.CommandOutput{Stdout: []byte(fixtureEngineID + " " + name + "\n")}
}

func podmanLossProbe(t *testing.T, listing core.CommandOutput) *ctlTestExecutor {
	return &ctlTestExecutor{execute: func(cmd *core.CommandSpec) (core.CommandOutput, error) {
		switch cmd.Purpose {
		case "check for Mjolnir session container":
			return listing, nil
		default:
			t.Fatalf("unexpected command during classification: %s", cmd.Purpose)
			return core.CommandOutput{}, nil
		}
	}}
}

// isolatedEnvironmentChild runs the calling test alone in a child with its
// own store and reports whether this is that child. The parent returns after
// the child passed.
func isolatedEnvironmentChild(t *testing.T, marker string) bool {
	t.Helper()
	if _, ok := os.LookupEnv(marker); ok {
		return true
	}
	runIsolatedChild(t, targets.NewIsolatedTest(targets.TestName("controller::environment::tests", t.Name())).
		IsolatedStore(t.TempDir()).
		Env(marker, "1"))
	return false
}

func TestRemovedHostRetirementDoesNotContactHost(t *testing.T) {
	const test = "removed_host_retirement_does_not_contact_host"
	if !isolatedEnvironmentChild(t, "MJ_TEST_REMOVED_HOST_RETIREMENT") {
		return
	}
	installIsolatedWriter(t)
	session := store.CheckpointTestSession("11111111111111111111111111111111")
	session.TargetTemplateID = "removed"
	machine, err := core.NewMachineID("removed")
	requireNoError(t, err)
	session.MachineID = &machine
	session.Target = core.TargetLocatorSshBare{
		Host:      "removed.example.test",
		Workspace: "/workspace/" + session.ID,
		WorkerID:  nil,
	}
	requireNoError(t, store.SaveSession(&session))
	environment, err := store.SessionEnvironment(session.ID)
	requireNoError(t, err)
	if environment == nil {
		t.Fatal("the session has no environment")
	}
	executor := newControlledExecutor(nil, false)
	permit, err := store.WorkerTestPermit(context.Background(), session.ID, test)
	requireNoError(t, err)
	if permit == nil {
		t.Fatal("the gate refused the test permit")
	}
	defer permit.Release()
	ctx := permit.ScopeBlocking(context.Background())
	_, err = store.WorkerTestRunBlocking(ctx, session.ID, test, executor, func(ctx context.Context) (struct{}, error) {
		loss := ConfirmedTargetLoss{
			target:           session.Target,
			machineID:        session.MachineID,
			targetTemplateID: session.TargetTemplateID,
			ec2:              nil,
			machine:          nil,
			template:         nil,
		}
		config := core.Config{}
		_, _, err := retireOwnedEnvironmentWithLoss(
			ctx,
			*environment,
			&config,
			executor,
			BranchDispositionKeep,
			CheckoutDispositionKeepWhenDirty,
			cloneRetirementPrerequisiteNone,
			&loss,
		)
		return struct{}{}, err
	})
	requireNoError(t, err)
	if operations := executor.recorded(); len(operations) != 0 {
		t.Fatalf("%v", operations)
	}
}

// ec2Fake is the tests' `Fake`: `aws` answers a terminated instance or
// fails, and every other command fails to reach its host.
type ec2Fake struct {
	terminated bool
	calls      atomic.Int64
}

func (f *ec2Fake) executor() *ctlTestExecutor {
	return &ctlTestExecutor{execute: func(command *core.CommandSpec) (core.CommandOutput, error) {
		if command.Program == "aws" {
			f.calls.Add(1)
			if f.terminated {
				return core.CommandOutput{Status: 0, Stdout: []byte(`{"Reservations":[{"Instances":[{"InstanceId":"i-test","State":{"Name":"terminated"}}]}]}`), Stderr: []byte{}}, nil
			}
			return core.CommandOutput{}, errors.New("injected AWS failure")
		}
		return core.CommandOutput{Status: 255, Stdout: []byte{}, Stderr: []byte("injected SSH failure")}, nil
	}}
}

func TestInterruptedEc2RetirementRequeriesBeforeSkippingCleanup(t *testing.T) {
	const test = "interrupted_ec2_retirement_requeries_before_skipping_cleanup"
	if !isolatedEnvironmentChild(t, "MJ_TEST_REQUERY_EC2_RETIREMENT") {
		return
	}
	installIsolatedWriter(t)
	records := core.Ec2RecordsDir()
	operation := filepath.Join(records, "test-operation")
	requireNoError(t, os.MkdirAll(operation, 0o777))
	requireNoError(t, os.WriteFile(filepath.Join(operation, "resources.json"), []byte(`{"operation":"test-operation","region":"us-east-1","instance_id":"i-test","state":"active"}`), 0o666))
	configPath := filepath.Join(filepath.Dir(records), "config.toml")
	requireNoError(t, os.WriteFile(configPath, []byte(fmt.Sprintf("version = 1\n[machines.box]\nkind = \"ssh\"\nhost = \"box.example.test\"\nidentity_file = %s\n[targets.box]\nkind = \"bare\"\nmachine = \"box\"\n", tomlBasicString(filepath.Join(operation, "id_ed25519")))), 0o666))
	config, err := core.ConfigLoadFrom(configPath)
	requireNoError(t, err)
	session := boxSession(t)
	session.State = core.SessionStateRunning
	requireNoError(t, store.SaveSession(&session))
	_, err = store.PublishGeneration(session.ID, 1, 0, "test-generation", store.MirrorManifestSHA256([]byte("{}")), false)
	requireNoError(t, err)
	controller := &Controller{Config: config}
	controller.State.Sessions.Insert(session.ID, session)
	durableState := func() core.SessionState {
		t.Helper()
		record, err := store.ReadDurableSessionRecord(session.ID)
		requireNoError(t, err)
		if record == nil {
			t.Fatal("the durable session disappeared")
		}
		return record.State
	}
	awsFake(t, nil)
	failing := &ec2Fake{terminated: false}
	_, err = ClassifyTargetLoss(controller, session.ID, failing.executor())
	if err == nil || !strings.Contains(err.Error(), "Fix AWS access") {
		t.Fatalf("%v", err)
	}
	// A query AWS did not answer is the controller's failure, not a reason
	// for the person; an answer that the instance still runs is one.
	if _, refused := core.RefusalOf(err); refused {
		t.Fatalf("a failed AWS query was a refusal: %v", err)
	}
	running := "running"
	_, err = ClassifyTargetLoss(controller, session.ID, awsFake(t, &running))
	if refusal, ok := core.RefusalOf(err); !ok || refusal.IsFinal() || !strings.Contains(refusal.Message(), "EC2 host box is not terminated but is unreachable") {
		t.Fatalf("a running instance answered %v", err)
	}
	// A running instance does not show that a probe which failed on this side
	// would have found the host unreachable.
	probeFails := &ctlTestExecutor{execute: func(*core.CommandSpec) (core.CommandOutput, error) {
		return core.CommandOutput{}, errors.New("injected probe failure")
	}}
	_, err = ClassifyTargetLoss(controller, session.ID, probeFails)
	if _, refused := core.RefusalOf(err); err == nil || refused || !strings.Contains(err.Error(), "could not be checked") {
		t.Fatalf("a failed probe of a running instance answered %v", err)
	}
	// A record that cannot be decoded may still name a running instance, so
	// it is no reason the person can act on.
	resources := filepath.Join(operation, "resources.json")
	recorded, err := os.ReadFile(resources)
	requireNoError(t, err)
	requireNoError(t, os.WriteFile(resources, []byte("{"), 0o666))
	_, err = ClassifyTargetLoss(controller, session.ID, awsFake(t, &running))
	if _, refused := core.RefusalOf(err); err == nil || refused || !strings.Contains(err.Error(), "invalid EC2 record") {
		t.Fatalf("an unreadable EC2 record answered %v", err)
	}
	requireNoError(t, os.WriteFile(resources, recorded, 0o666))
	if state := durableState(); state != core.SessionStateRunning {
		t.Fatalf("%v", state)
	}
	state := "terminated"
	awsFake(t, &state)
	terminated := &ec2Fake{terminated: true}
	classified, err := ClassifyTargetLoss(controller, session.ID, terminated.executor())
	requireNoError(t, err)
	lost, ok := classified.(TargetLossClassificationLost)
	if !ok {
		t.Fatalf("expected loss: %#v", classified)
	}
	loss := lost.Value
	originalBytes, err := os.ReadFile(configPath)
	requireNoError(t, err)
	original := string(originalBytes)
	requireNoError(t, os.WriteFile(configPath, []byte(strings.ReplaceAll(original, "box.example.test", "changed.example.test")), 0o666))
	if _, err := CommitConfirmedTargetLoss(&session, loss); err == nil {
		t.Fatal("a changed host committed the loss")
	}
	if state := durableState(); state != core.SessionStateRunning {
		t.Fatalf("%v", state)
	}
	requireNoError(t, os.WriteFile(configPath, []byte(original), 0o666))
	committed, err := CommitConfirmedTargetLoss(&session, loss)
	requireNoError(t, err)
	if committed != core.SessionStateError {
		t.Fatalf("%v", committed)
	}
	errorSession, err := store.ReadDurableSessionRecord(session.ID)
	requireNoError(t, err)
	currentBytes, err := os.ReadFile(configPath)
	requireNoError(t, err)
	current := string(currentBytes)
	requireNoError(t, os.WriteFile(configPath, []byte(strings.ReplaceAll(current, "box.example.test", "changed.example.test")), 0o666))
	if _, err := CommitConfirmedTargetLoss(errorSession, loss); err == nil {
		t.Fatal("a changed host reconfirmed the loss")
	}
	requireNoError(t, os.WriteFile(configPath, []byte(current), 0o666))
	reconfirmed, err := CommitConfirmedTargetLoss(errorSession, loss)
	requireNoError(t, err)
	if reconfirmed != core.SessionStateError {
		t.Fatalf("%v", reconfirmed)
	}
	environment, err := store.SessionEnvironment(session.ID)
	requireNoError(t, err)
	_, _, err = store.BeginEnvironmentRetirement(environment.ID)
	requireNoError(t, err)
	environment, err = store.SessionEnvironment(session.ID)
	requireNoError(t, err)
	if environment.Phase != store.EnvironmentPhaseRetiring {
		t.Fatalf("%v", environment.Phase)
	}
	permit, err := store.WorkerTestPermit(context.Background(), session.ID, test)
	requireNoError(t, err)
	if permit == nil {
		t.Fatal("the gate refused the test permit")
	}
	defer permit.Release()
	ctx := permit.ScopeBlocking(context.Background())
	for _, terminated := range []bool{false, true} {
		fake := &ec2Fake{terminated: terminated}
		executor := fake.executor()
		_, err := store.WorkerTestRunBlocking(ctx, session.ID, test, executor, func(ctx context.Context) (struct{}, error) {
			_, _, err := retireOwnedEnvironment(ctx, *environment, &config, executor, BranchDispositionKeep, CheckoutDispositionRemove)
			return struct{}{}, err
		})
		if calls := fake.calls.Load(); calls != 0 {
			t.Fatalf("aws ran %d times", calls)
		}
		if err == nil {
			t.Fatal("retirement without fresh evidence must attempt the worker stop")
		}
	}
}

// Hard-won: old-placement cleanup cleared the replacement worker's restart intent.
func TestRetiringAMoveSourcePreservesTheDestinationRestartIntent(t *testing.T) {
	skipLocalBareOnWindows(t)
	if !isolatedEnvironmentChild(t, "MJ_TEST_MOVE_SOURCE_RETIREMENT") {
		return
	}
	// The child reaches subagents.rs cleanup_owned_reports (another unit).
	skipWhenUnported(t, func() { retiringAMoveSourceChild(t) })
}

func retiringAMoveSourceChild(t *testing.T) {
	t.Helper()
	installIsolatedWriter(t)
	directory := t.TempDir()
	session := store.CheckpointTestSession("11111111111111111111111111111111")
	session.TargetTemplateID = "local"
	session.Target = core.TargetLocatorLocalBare{WorkerRoot: filepath.Join(directory, "source", session.ID)}
	requireNoError(t, store.SaveSession(&session))
	source, err := store.SessionEnvironment(session.ID)
	requireNoError(t, err)
	if source == nil {
		t.Fatal("the session has no environment")
	}
	session.Target = core.TargetLocatorLocalBare{WorkerRoot: filepath.Join(directory, "destination", session.ID)}
	requireNoError(t, store.SaveSession(&session))
	executor := newControlledExecutor(nil, false)
	intent := store.WorkerRestartIntent{
		OperationID:  "replacement",
		Target:       session.Target,
		DesiredBuild: "test-build",
	}
	const launch = "Move destination launch"
	owner, err := store.WorkerTestPermit(context.Background(), session.ID, launch)
	requireNoError(t, err)
	if owner == nil {
		t.Fatal("the gate refused the test permit")
	}
	defer owner.Release()
	ctx := owner.ScopeBlocking(context.Background())
	_, err = store.WorkerTestRunBlocking(ctx, session.ID, launch, executor, func(ctx context.Context) (struct{}, error) {
		if err := store.BeginWorkerRestart(ctx, session.ID, &intent); err != nil {
			return struct{}{}, err
		}
		required, err := store.Require(ctx, session.ID)
		requireNoError(t, err)
		admission := required.Admission()
		config := core.DefaultConfig()
		authority, err := reclamationAcquire(ctx, &admission, *source, &config, executor)
		requireNoError(t, err)
		requireNoError(t, authority.removeTargets(ctx, executor))
		return struct{}{}, authority.Finish()
	})
	requireNoError(t, err)
	loaded, err := store.LoadWorkerRestart(session.ID)
	requireNoError(t, err)
	if loaded == nil || !reflect.DeepEqual(*loaded, intent) {
		t.Fatalf("%+v != %+v", loaded, intent)
	}
	requireNoError(t, store.AdmitEnvironmentWorker(session.ID, session.Target))
}

// Hard-won: #1506: retirement serialized historical workers and stopped each twice.
func TestRetirementDrainsAnAdmittedChildAndRefusesLaterLaunchAndRegistration(t *testing.T) {
	skipLocalBareOnWindows(t)
	if !isolatedEnvironmentChild(t, "MJ_TEST_ENVIRONMENT_ADMISSION") {
		return
	}
	// The child reaches subagents.rs cleanup_owned_reports (another unit).
	skipWhenUnported(t, func() { retirementDrainsAnAdmittedChildChild(t) })
}

func retirementDrainsAnAdmittedChildChild(t *testing.T) {
	t.Helper()
	installIsolatedWriter(t)
	directory := t.TempDir()
	parent := store.CheckpointTestSession("11111111111111111111111111111111")
	parent.State = core.SessionStateRunning
	parent.Target = core.TargetLocatorLocalBare{WorkerRoot: filepath.Join(directory, parent.ID)}
	requireNoError(t, store.SaveSession(&parent))
	child := parent
	child.ID = "22222222222222222222222222222222"
	child.Target = core.TargetLocatorLocalBare{WorkerRoot: filepath.Join(directory, child.ID)}
	relation := core.SubagentRecord{
		TaskType:         nil,
		SpawnWorktree:    nil,
		Kind:             core.SubagentKindWorker,
		ReviewerLaunch:   nil,
		ChildSessionID:   child.ID,
		ParentSessionID:  parent.ID,
		TaskName:         "ownership race",
		ProfileID:        "codex",
		Model:            nil,
		Effort:           nil,
		WorkingDirectory: "",
		InitialPrompt:    "work",
		RequestKey:       "ownership-race",
		CreatedAt:        parent.CreatedAt,
		NoticedTurn:      nil,
		ReportedFinish:   nil,
		HandbackTool:     false,
		Orchestrator:     false,
	}
	requireNoError(t, store.SaveSubagentSession(&child, &relation))
	grandchild := child
	grandchild.ID = "01010101010101010101010101010101"
	grandchild.Target = core.TargetLocatorLocalBare{WorkerRoot: filepath.Join(directory, grandchild.ID)}
	grandchildRelation := relation
	grandchildRelation.Kind = core.SubagentKindReviewer
	grandchildRelation.ChildSessionID = grandchild.ID
	grandchildRelation.ParentSessionID = child.ID
	grandchildRelation.RequestKey = "grandchild-ownership-race"
	requireNoError(t, store.SaveSubagentSession(&grandchild, &grandchildRelation))
	executor := newControlledExecutor(newTestBarrier(3), true)
	gate := store.WorkerTestGate()
	ctx := context.Background()
	childAdmission, err := gate.EnterForeground(ctx, child.ID, "accepted child launch", core.LifecycleOriginPerson, new(atomic.Bool), executor)
	requireNoError(t, err)
	admitted, err := store.WorkerPermitAcquire(ctx, child.ID, childAdmission)
	requireNoError(t, err)
	childAdmission.Release()
	if attempt, refusal := gate.TryStart(child.ID, core.BackgroundWorkWorkerReplacement); refusal == nil {
		attempt.Release()
		t.Fatal("a replacement started under an accepted child launch")
	}
	requireNoError(t, store.AdmitEnvironmentWorker(child.ID, child.Target))
	environment, err := store.SessionEnvironment(parent.ID)
	requireNoError(t, err)
	destroyed, err := store.BeginSessionDestroy(parent.ID)
	requireNoError(t, err)
	if !reflect.DeepEqual(destroyed, []string{child.ID}) {
		t.Fatalf("%v", destroyed)
	}
	if err := store.AdmitEnvironmentWorker(child.ID, child.Target); err == nil {
		t.Fatal("a worker was admitted to a destroyed environment")
	}
	later := child
	later.ID = "33333333333333333333333333333333"
	laterRelation := relation
	laterRelation.ChildSessionID = later.ID
	laterRelation.RequestKey = "later-ownership-race"
	if err := store.SaveSubagentSession(&later, &laterRelation); err == nil {
		t.Fatal("a child registered under a destroyed parent")
	}
	parentForeground, err := gate.EnterForeground(ctx, parent.ID, "environment retirement", core.LifecycleOriginPerson, new(atomic.Bool), executor)
	requireNoError(t, err)
	parentAdmission := parentForeground.Admission()
	parentForeground.Release()
	defer parentAdmission.Release()
	type acquired struct {
		authority reclamation
		err       error
	}
	retiring := make(chan acquired, 1)
	go func() {
		admission := parentAdmission.Clone()
		defer admission.Release()
		config := core.DefaultConfig()
		authority, err := reclamationAcquire(ctx, &admission, *environment, &config, executor)
		retiring <- acquired{authority, err}
	}()
	select {
	case <-executor.waiting:
	case <-time.After(5 * time.Second):
		t.Fatal("retirement never waited for the accepted launch")
	}
	if operations := executor.recorded(); len(operations) != 0 {
		t.Fatalf("no writer may be stopped or files removed before the accepted launch settles: %v", operations)
	}
	// A lower-ID grandchild must remain available to the child owner.
	// ID-only retirement ordering would hold it while waiting on child,
	// deadlocking the ordinary parent-to-descendant teardown order.
	nestedContext, cancel := context.WithTimeout(ctx, 5*time.Second)
	nested, err := gate.EnterForeground(nestedContext, grandchild.ID, "nested child teardown", core.LifecycleOriginPerson, new(atomic.Bool), executor)
	cancel()
	if err != nil {
		t.Fatalf("retirement cannot take a descendant before its ancestor: %v", err)
	}
	nested.Release()
	admitted.Release()
	result := <-retiring
	if result.err == nil {
		result.authority.release()
		t.Fatal("stop failures must refuse reclamation")
	}
	message := result.err.Error()
	if !strings.Contains(message, parent.ID) || !strings.Contains(message, child.ID) {
		t.Fatalf("%s", message)
	}
	if operations := executor.recorded(); len(operations) != 3 {
		t.Fatalf("no deletion after a stop failure: %v", operations)
	}
	executor.clearRecorded()
	executor.failStops.Store(false)
	environment, err = store.SessionEnvironment(parent.ID)
	requireNoError(t, err)
	config := core.DefaultConfig()
	authority, err := reclamationAcquire(ctx, &parentAdmission, *environment, &config, executor)
	requireNoError(t, err)
	// The three workers stop concurrently: one kill per worker.
	operations := executor.recorded()
	if !slices.Equal(operations, []string{"kill retired Mjolnir worker daemon", "kill retired Mjolnir worker daemon", "kill retired Mjolnir worker daemon"}) {
		t.Fatalf("%v", operations)
	}
	requireNoError(t, authority.removeTargets(ctx, executor))
	requireNoError(t, authority.Finish())
	if err := store.AdmitEnvironmentWorker(child.ID, child.Target); err == nil {
		t.Fatal("a worker was admitted to a reclaimed environment")
	}
	state, err := store.LoadState()
	requireNoError(t, err)
	if state.Sessions.ContainsKey(later.ID) {
		t.Fatal("the refused child was recorded")
	}
}

func TestRecordedEc2TombstoneSettlesStoppedCleanupOnReusedIP(t *testing.T) {
	if !isolatedEnvironmentChild(t, "MJ_TEST_RECORDED_EC2_TOMBSTONE") {
		return
	}
	installIsolatedWriter(t)
	records := core.Ec2RecordsDir()
	op := strings.Repeat("a", 32)
	oldDir := filepath.Join(records, op)
	configPath := core.CurrentConfigLayout().ConfigTOML()
	requireNoError(t, os.MkdirAll(filepath.Dir(configPath), 0700))
	requireNoError(t, os.WriteFile(configPath, []byte("version = 1\n"), 0600))
	for _, operation := range []string{op, strings.Repeat("b", 32)} {
		id := "i-" + operation
		record := Ec2Record{Operation: operation, Target: "box", Region: "us-east-1", Account: "123", InstanceID: &id, State: Ec2RecordStateActive, LaunchAcknowledged: operation == op}
		requireNoError(t, record.Save(records))
		inventory := `<Response><reservationSet/></Response>`
		if record.LaunchAcknowledged {
			inventory = fmt.Sprintf(`<Response><reservationSet><item><instancesSet><item><instanceId>%s</instanceId><instanceState><name>terminated</name></instanceState><tagSet><item><key>mj:operation</key><value>%s</value></item></tagSet></item></instancesSet></item></reservationSet></Response>`, id, operation)
		}
		cloud := (&spotFixtureExecutor{responses: map[string]string{
			"get-caller-identity":      `<GetCallerIdentityResponse><GetCallerIdentityResult><Account>123</Account></GetCallerIdentityResult></GetCallerIdentityResponse>`,
			"describe-instances":       inventory,
			"describe-addresses":       `<Response><addressesSet/></Response>`,
			"describe-security-groups": `<Response><securityGroupInfo/></Response>`,
			"describe-key-pairs":       `<Response><keySet/></Response>`,
		}}).cloud(t)
		requireNoError(t, Ec2Destroy(t.Context(), records, configPath, operation, cloud))
		if _, err := os.Stat(filepath.Join(records, operation)); !os.IsNotExist(err) {
			t.Fatalf("operation directory remains: %v", err)
		}
		term, found, err := store.LoadEc2TerminatedOperation(operation)
		requireNoError(t, err)
		if !found || term.InstanceID != id {
			t.Fatalf("missing termination: %+v", term)
		}
	}
	oldKey := filepath.Join(oldDir, "id_ed25519")
	newKey := filepath.Join(records, "new-operation", "id_ed25519")
	requireNoError(t, os.WriteFile(configPath, []byte(fmt.Sprintf("version = 1\n[machines.box]\nkind = \"ssh\"\nhost = \"box.example.test\"\nidentity_file = %s\n[targets.box]\nkind = \"bare\"\nmachine = \"box\"\n", tomlBasicString(newKey))), 0o666))
	config, err := core.ConfigLoadFrom(configPath)
	requireNoError(t, err)
	session := boxSession(t)
	session.State = core.SessionStateStopped
	session.TargetRuntime = &core.TargetRuntimeSettings{Connection: core.TargetConnectionSsh{SSH: core.SshConnection{Host: "box.example.test", IdentityFile: &oldKey}}, ExecutionPolicy: core.ExecutionPolicyUnconstrained}
	requireNoError(t, store.SaveSession(&session))
	controller := &Controller{Config: config}
	controller.State.Sessions.Insert(session.ID, session)
	executor := newControlledExecutor(nil, false)
	if err := controller.startParkedTarget(session.ID, nil, executor); err == nil || !strings.Contains(err.Error(), "terminated") {
		t.Fatalf("parked wake: %v", err)
	}
	raw := session
	raw.ProjectDirectory = ptrEc2Test("/workspace/raw")
	raw.TargetRuntime = nil
	requireNoError(t, controller.removeRawLaunchRecord(&raw, executor))
	classification, err := ClassifyTargetLoss(controller, session.ID, executor)
	requireNoError(t, err)
	loss, ok := classification.(TargetLossClassificationLost)
	if !ok {
		t.Fatalf("got %T", classification)
	}
	if !loss.Value.StillMatches(&session, &config) {
		t.Fatal("loss did not match recorded placement")
	}
	permit, err := store.WorkerTestPermit(context.Background(), session.ID, "ec2 tombstone")
	requireNoError(t, err)
	defer permit.Release()
	ctx := permit.ScopeBlocking(context.Background())
	_, err = store.WorkerTestRunBlocking(ctx, session.ID, "ec2 tombstone", executor, func(ctx context.Context) (struct{}, error) {
		return struct{}{}, controller.cleanupStoppedTargetWith(ctx, session.ID, executor, func(*core.SessionRecord) error { return nil }, false)
	})
	requireNoError(t, err)
	if got := controller.State.Sessions.GetShared(session.ID); got.Target != nil || got.State != core.SessionStateStopped {
		t.Fatalf("not settled: %+v", got)
	}
	if calls := executor.recorded(); len(calls) != 0 {
		t.Fatalf("unexpected subprocesses: %v", calls)
	}
	environment, err := store.SessionEnvironment(session.ID)
	requireNoError(t, err)
	if environment == nil || environment.Phase != store.EnvironmentPhaseReclaimed {
		t.Fatalf("environment not reclaimed: %+v", environment)
	}
}

func TestRecordedPlacementLossRotatedIdentity(t *testing.T) {
	old := filepath.Join(t.TempDir(), "id_old")
	newKey := filepath.Join(t.TempDir(), "id_new")
	session := boxSession(t)
	session.TargetRuntime = &core.TargetRuntimeSettings{Connection: core.TargetConnectionSsh{SSH: core.SshConnection{IdentityFile: &old}}}
	config := core.DefaultConfig()
	config.Machines[*session.MachineID] = core.MachineSsh{SSH: core.SshConnection{IdentityFile: &newKey}}
	loss, err := recordedPlacementLoss(&session, &config, newControlledExecutor(nil, false))
	if loss != nil || err != nil {
		t.Fatalf("ordinary key rotation: %v %v", loss, err)
	}
	old = filepath.Join(core.Ec2RecordsDir(), "missing-operation", "id_ed25519")
	loss, err = recordedPlacementLoss(&session, &config, newControlledExecutor(nil, false))
	if loss != nil || err == nil {
		t.Fatalf("managed key rotation: %v %v", loss, err)
	}

	// Template-backed legacy EC2 session: missing record triggers guidance,
	// while a live record preserves template SSH key rotation.
	t.Setenv("MJ_CONFIG_DIR", t.TempDir())
	templateOp := strings.Repeat("a", 32)
	templateOld := filepath.Join(core.Ec2RecordsDir(), templateOp, "id_ed25519")
	templateSession := boxSession(t)
	templateSession.MachineID = nil
	templateSession.TargetTemplateID = "spot-template"
	templateSession.TargetRuntime = &core.TargetRuntimeSettings{Connection: core.TargetConnectionSsh{SSH: core.SshConnection{Host: "box.example.test", IdentityFile: &templateOld}}}
	templateConfig := core.DefaultConfig()
	templateConfig.Targets["spot-template"] = core.TargetTemplateSshBare{SSH: core.SshConnection{Host: "box.example.test", IdentityFile: &newKey}}
	loss, err = recordedPlacementLoss(&templateSession, &templateConfig, newControlledExecutor(nil, false))
	if loss != nil || err == nil || !strings.Contains(err.Error(), "mj destroy --session") {
		t.Fatalf("template-backed missing EC2 record: loss=%v err=%v", loss, err)
	}
	instanceID := "i-live"
	rec := Ec2Record{Operation: templateOp, Target: "spot-template", Region: "us-east-1", InstanceID: &instanceID, State: Ec2RecordStateActive}
	requireNoError(t, rec.Save(core.Ec2RecordsDir()))
	loss, err = recordedPlacementLoss(&templateSession, &templateConfig, newControlledExecutor(nil, false))
	if loss != nil || err != nil {
		t.Fatalf("template-backed live key rotation: loss=%v err=%v", loss, err)
	}
}

func TestRecordedEc2MixedWorkerReclamation(t *testing.T) {
	if !isolatedEnvironmentChild(t, "MJ_TEST_EC2_MIXED") {
		return
	}
	installIsolatedWriter(t)
	parent := boxSession(t)
	parent.State = core.SessionStateRunning
	key := filepath.Join(core.Ec2RecordsDir(), "old", "id_ed25519")
	parent.TargetRuntime = &core.TargetRuntimeSettings{Connection: core.TargetConnectionSsh{SSH: core.SshConnection{Host: "box.example.test", IdentityFile: &key}}, ExecutionPolicy: core.ExecutionPolicyUnconstrained}
	requireNoError(t, store.SaveSession(&parent))
	child := parent
	child.ID = strings.Repeat("2", 32)
	child.Target = core.TargetLocatorSshBare{Host: "live.test", Workspace: "/workspace/" + child.ID}
	child.MachineID = nil
	child.TargetTemplateID = "live"
	child.TargetRuntime = &core.TargetRuntimeSettings{Connection: core.TargetConnectionSsh{SSH: core.SshConnection{Host: "live.test", ExtraArgs: []string{"-o", "UserKnownHostsFile=/etc/ssh/known_hosts " + filepath.Join(core.Ec2RecordsDir(), "old", "known_hosts")}}}, ExecutionPolicy: core.ExecutionPolicyUnconstrained}
	child.TargetRuntime.Kind = core.LocatorKindName(child.Target)
	relation := core.SubagentRecord{Kind: core.SubagentKindWorker, ChildSessionID: child.ID, ParentSessionID: parent.ID, TaskName: "live", ProfileID: "codex", InitialPrompt: "work", RequestKey: "live", CreatedAt: parent.CreatedAt}
	requireNoError(t, store.SaveSubagentSession(&child, &relation))
	requireNoError(t, store.RecordEc2Termination(store.Ec2TerminatedOperationRecord{Operation: "old"}))
	env, err := store.SessionEnvironment(parent.ID)
	requireNoError(t, err)
	config := core.DefaultConfig()
	executor := newControlledExecutor(nil, false)
	requireNoError(t, store.WorkerTestScope(t.Context(), child.ID, func(ctx context.Context) error {
		return stopWorkersInEnvironmentsWithLoss(ctx, child.ID, &config, executor, []*store.EnvironmentRecord{env}, nil)
	}))
	if calls := executor.recorded(); len(calls) == 0 {
		t.Fatal("skipped reachable worker")
	}
	executor.clearRecorded()
	requireNoError(t, store.WorkerTestScope(t.Context(), parent.ID, func(ctx context.Context) error {
		permit, err := store.Require(ctx, parent.ID)
		if err != nil {
			return err
		}
		admission := permit.Admission()
		authority, err := reclamationAcquire(ctx, &admission, *env, &config, executor)
		if err != nil {
			return err
		}
		defer authority.release()
		if !authority.removedPlacement || len(authority.workers) != 1 || authority.workers[0].V0.SessionID != child.ID {
			t.Error("wrong workers retained")
		}
		return nil
	}))
	if calls := executor.recorded(); !slices.Equal(calls, []string{"kill retired Mjolnir worker daemon"}) {
		t.Fatalf("unexpected calls: %v", calls)
	}
}

func TestWorkerSharesPlacementDoesNotMatchNonEc2WorkerByMachineID(t *testing.T) {
	box := core.MachineID("box")
	oldKey := filepath.Join(core.Ec2RecordsDir(), strings.Repeat("a", 32), "id_ed25519")
	manualKey := filepath.Join(t.TempDir(), "id_manual")
	ec2Placement := &store.EnvironmentPlacement{
		Target:           core.TargetLocatorSshBare{Host: "box.example.test", Workspace: "/ws/owner"},
		TargetTemplateID: "box",
		MachineID:        &box,
		Runtime:          &core.TargetRuntimeSettings{Connection: core.TargetConnectionSsh{SSH: core.SshConnection{Host: "box.example.test", IdentityFile: &oldKey}}},
	}
	manualWorker := &store.EnvironmentWorker{
		SessionID:        strings.Repeat("2", 32),
		Target:           core.TargetLocatorSshBare{Host: "box.example.test", Workspace: "/ws/worker"},
		TargetTemplateID: "box",
		MachineID:        &box,
		Runtime:          &core.TargetRuntimeSettings{Connection: core.TargetConnectionSsh{SSH: core.SshConnection{Host: "box.example.test", IdentityFile: &manualKey}}},
	}
	if workerSharesPlacement(ec2Placement, manualWorker) {
		t.Fatal("EC2 placement matched non-EC2 worker by machine name")
	}
	sharedKnownHostsWorker := *manualWorker
	sharedKnownHostsWorker.Runtime = &core.TargetRuntimeSettings{Connection: core.TargetConnectionSsh{SSH: core.SshConnection{
		Host:         "other.example.test",
		IdentityFile: &manualKey,
		ExtraArgs:    []string{"-o", "UserKnownHostsFile=/etc/ssh/known_hosts " + filepath.Join(core.Ec2RecordsDir(), strings.Repeat("a", 32), "known_hosts")},
	}}}
	if workerSharesPlacement(ec2Placement, &sharedKnownHostsWorker) {
		t.Fatal("EC2 placement matched unrelated worker sharing UserKnownHostsFile")
	}
	sameOpWorker := *manualWorker
	sameOpWorker.Runtime = ec2Placement.Runtime
	if !workerSharesPlacement(ec2Placement, &sameOpWorker) {
		t.Fatal("EC2 placement did not match same-operation worker")
	}
	manualPlacement := *ec2Placement
	manualPlacement.Runtime = manualWorker.Runtime
	ec2Worker := *manualWorker
	ec2Worker.Runtime = ec2Placement.Runtime
	if workerSharesPlacement(&manualPlacement, &ec2Worker) {
		t.Fatal("non-EC2 placement matched EC2 worker by machine name")
	}
}

func TestCommitConfirmedTargetLossSQLiteOnlySetsTargetMissing(t *testing.T) {
	if !isolatedEnvironmentChild(t, "MJ_TEST_EC2_COMMIT_SQLITE_ONLY") {
		return
	}
	installIsolatedWriter(t)
	op := strings.Repeat("e", 32)
	key := filepath.Join(core.Ec2RecordsDir(), op, "id_ed25519")
	newKey := filepath.Join(core.Ec2RecordsDir(), strings.Repeat("f", 32), "id_ed25519")
	session := boxSession(t)
	session.State = core.SessionStateRunning
	session.TargetRuntime = &core.TargetRuntimeSettings{
		Kind:            core.LocatorKindName(session.Target),
		Connection:      core.TargetConnectionSsh{SSH: core.SshConnection{Host: "box.example.test", IdentityFile: &key}},
		ExecutionPolicy: core.ExecutionPolicyUnconstrained,
	}
	requireNoError(t, store.SaveSession(&session))
	requireNoError(t, store.RecordEc2Termination(store.Ec2TerminatedOperationRecord{Operation: op, InstanceID: "i-gone", Region: "us-east-1", Account: "123", TargetName: "box"}))

	cfg := core.DefaultConfig()
	cfg.Machines[*session.MachineID] = core.MachineSsh{SSH: core.SshConnection{Host: "box.example.test", IdentityFile: &newKey}, WorkspacePrefix: "workspaces"}
	cfg.Targets[session.TargetTemplateID] = core.TargetTemplateSshBare{SSH: core.SshConnection{Host: "box.example.test", IdentityFile: &newKey}, WorkspacePrefix: "workspaces", Permissions: core.PermissionModeGuardian}
	requireNoError(t, cfg.Save())

	ctrl, err := ControllerLoad()
	requireNoError(t, err)
	classified, err := ClassifyTargetLoss(&ctrl, session.ID, newControlledExecutor(nil, false))
	requireNoError(t, err)
	lost, ok := classified.(TargetLossClassificationLost)
	if !ok || lost.Value == nil || lost.Value.ec2Operation != op {
		t.Fatalf("expected SQLite-confirmed loss for %s, got %#v", op, classified)
	}
	state, err := CommitConfirmedTargetLoss(&session, lost.Value)
	requireNoError(t, err)
	if state != core.SessionStateLost {
		t.Fatalf("state=%s, want lost", state)
	}
	reloaded, err := store.ReadDurableSessionRecord(session.ID)
	requireNoError(t, err)
	if reloaded == nil || reloaded.FailureKind() != core.SessionFailureTargetMissing {
		t.Fatalf("SQLite-only EC2 loss recorded failure kind %q, want %q", reloaded.FailureKind(), core.SessionFailureTargetMissing)
	}
}

func TestLossAffectedWorkersAndAdoptedMoveOwnership(t *testing.T) {
	if !isolatedEnvironmentChild(t, "MJ_TEST_LOSS_WORKERS") {
		return
	}
	installIsolatedWriter(t)
	owner := boxSession(t)
	requireNoError(t, store.SaveSession(&owner))
	child := owner
	child.ID = "22222222222222222222222222222222"
	child.Target = core.TargetLocatorSshBare{Host: "box.example.test", Workspace: "/workspace/" + child.ID}
	relation := core.SubagentRecord{Kind: core.SubagentKindWorker, ChildSessionID: child.ID, ParentSessionID: owner.ID, TaskName: "loss", ProfileID: "codex", InitialPrompt: "work", RequestKey: "loss", CreatedAt: owner.CreatedAt}
	requireNoError(t, store.SaveSubagentSession(&child, &relation))
	env, err := store.SessionEnvironment(owner.ID)
	requireNoError(t, err)
	checkWorkers := func(want ...string) {
		t.Helper()
		got, err := LossAffectedWorkers(owner.ID)
		requireNoError(t, err)
		if !slices.Equal(got, want) {
			t.Fatalf("workers=%v want %v", got, want)
		}
	}
	checkNoOwner := func(id string) {
		t.Helper()
		op := sampleCurrentOp(core.MovePhaseCapturing)
		op.Selection.SessionID = id
		op.PreparedDestination = &core.PreparedMoveDestination{State: core.PreparedDestinationStateAdopted{Target: owner.Target}}
		c := Controller{Config: core.DefaultConfig()}
		err := c.CleanupPreparedMoveDestination(t.Context(), &op, newControlledExecutor(nil, false))
		if err == nil || !strings.Contains(err.Error(), "no durable environment owner") {
			t.Fatalf("rollback for %s: %v", id, err)
		}
	}
	checkWorkers(owner.ID, child.ID)
	checkNoOwner(child.ID)
	_, _, err = store.BeginEnvironmentRetirement(env.ID)
	requireNoError(t, err)
	checkWorkers(owner.ID, child.ID)
	requireNoError(t, store.FinishEnvironmentRetirement(env.ID))
	checkWorkers(owner.ID)
	// A retry after retirement committed before SaveMoveOperation must still
	// recognize the reclaimed owned record and persist Released idempotently.
	op := sampleCurrentOp(core.MovePhaseCapturing)
	op.Selection.SessionID = owner.ID
	op.PreparedDestination = &core.PreparedMoveDestination{State: core.PreparedDestinationStateAdopted{Target: owner.Target}}
	requireNoError(t, store.SaveMoveOperation(&op))
	permit, err := store.WorkerTestPermit(t.Context(), owner.ID, "Move rollback")
	requireNoError(t, err)
	defer permit.Release()
	c := Controller{Config: core.DefaultConfig()}
	requireNoError(t, c.CleanupPreparedMoveDestination(permit.ScopeBlocking(t.Context()), &op, newControlledExecutor(nil, false)))
	if _, released := op.PreparedDestination.State.(core.PreparedDestinationStateReleased); !released {
		t.Fatalf("expected Released after reclaimed retry, got %#v", op.PreparedDestination.State)
	}
}

func TestDestroyStoppedRetiresUpgradeOnTerminatedEc2(t *testing.T) {
	for _, mode := range []string{"stopped", "retired"} {
		t.Run(mode, func(t *testing.T) { testDestroySSHUpgrade(t, mode) })
	}
}

func TestForceDestroyRemovedPlacementAttemptsUpgradeCleanup(t *testing.T) {
	testDestroySSHUpgrade(t, "removed")
}

func testDestroySSHUpgrade(t *testing.T, mode string) {
	retired := mode == "retired"
	removed := mode == "removed"
	if !isolatedEnvironmentChild(t, "MJ_TEST_DESTROY_TERMINATED_EC2_UPGRADE") {
		return
	}
	installIsolatedWriter(t)
	op := strings.Repeat("e", 32)
	key := filepath.Join(core.Ec2RecordsDir(), op, "id_ed25519")
	session := boxSession(t)
	session.State, session.Checkpoint = core.SessionStateStopped, nil
	const host = "box.example.test"
	plan := targets.ContainerUpgradeTestPlan(session.ID)
	plan.ImagePinReserved = true
	plan.Locator.Kind = core.TargetsTargetLocatorSshPodman
	connection := core.SshConnection{Host: host}
	if !removed {
		connection.IdentityFile = &key
	}
	ssh := core.SshTargetFromSshConnection(&connection)
	plan.Locator.SSH = &ssh
	session.Target = core.TargetLocatorSshPodman{
		Host: host, ContainerID: plan.Name,
		WorkspaceStorage: core.PodmanWorkspaceLocatorVolume{Name: plan.Locator.WorkspaceStorage.Name},
	}
	session.TargetRuntime = &core.TargetRuntimeSettings{
		Kind:            core.LocatorKindName(session.Target),
		Connection:      core.TargetConnectionSsh{SSH: connection},
		ExecutionPolicy: core.ExecutionPolicyUnconstrained,
	}
	requireNoError(t, store.SaveSession(&session))
	if !removed {
		requireNoError(t, store.RecordEc2Termination(store.Ec2TerminatedOperationRecord{Operation: op, InstanceID: "i-gone"}))
	}
	_, err := store.BeginContainerUpgrade(session.ID, "upgrade-test", new(atomic.Bool), plan, nil)
	requireNoError(t, err)
	outcome, err := store.TryCommitContainerUpgrade(session.ID, "upgrade-test", nil)
	requireNoError(t, err)
	if _, ok := outcome.(store.ContainerUpgradeCommitCommitted); !ok {
		t.Fatalf("commit = %#v", outcome)
	}
	if retired {
		requireNoError(t, store.RetireTestHarness(session.ID))
	}
	ctrl, err := ControllerLoad()
	requireNoError(t, err)
	var commands []string
	executor := &ctlTestExecutor{execute: func(cmd *core.CommandSpec) (core.CommandOutput, error) {
		if !removed {
			t.Errorf("unexpected command on terminated host: %v", cmd.Program)
		}
		commands = append(commands, strings.Join(cmd.Args, " "))
		return core.CommandOutput{}, errors.New("host unreachable")
	}}
	err = store.WorkerTestScope(t.Context(), session.ID, func(ctx context.Context) error {
		if removed {
			loss, ok := RemovedPlacementLoss(&session, &ctrl.Config)
			if !ok {
				return errors.New("expected removed placement")
			}
			result, err := ctrl.ForceDestroySessionWithLoss(ctx, session.ID, executor, BranchDispositionKeep, &loss)
			if err == nil {
				text := strings.Join(commands, "\n")
				if !strings.Contains(text, plan.SourceID) || !strings.Contains(text, "mj-container-upgrade/") || !strings.Contains(strings.Join(result.Warnings, " "), "retained container upgrade") {
					t.Errorf("cleanup commands %v, warnings %v", commands, result.Warnings)
				}
			}
			return err
		}
		if retired {
			_, err := ctrl.ForceDestroySession(ctx, session.ID, executor, BranchDispositionKeep)
			return err
		}
		_, _, err := ctrl.DestroySessionControlledWithCheckoutAndLoss(ctx, session.ID, executor, BranchDispositionKeep, CheckoutDispositionRemove, nil)
		return err
	})
	requireNoError(t, err)
	intent, err := store.LoadSessionRestart(session.ID)
	requireNoError(t, err)
	if intent != nil {
		t.Error("destroy left the container upgrade intent")
	}
}

// The check of a failed session's missing target asks only the engine
// whether the container exists. It takes no container recovery lock, so a
// Resume of the same container is not held up by a check stalled on a slow
// engine.
func TestAStalledMissingTargetCheckDoesNotHoldTheContainerRecoveryLock(t *testing.T) {
	if !inIsolatedStore(t) {
		return
	}
	var container core.ContainerTemplate
	requireNoError(t, json.Unmarshal([]byte("{}"), &container)) // Its defaults come from decoding.
	container.Image = "target"
	session := RawSessionOn("podman", "/workspace/project")
	session.State = core.SessionStateError
	name, err := core.ResourceName(session.ID)
	requireNoError(t, err)
	session.Target = core.TargetLocatorLocalPodman{ContainerID: name, WorkspaceStorage: core.PodmanWorkspaceLocatorVolume{Name: "workspace"}}
	config := ResumeCompatibilityConfig()
	config.Profiles[session.LastProfile] = core.NewHarnessProfile(session.HarnessKind, "/profile")
	config.Targets["podman"] = core.TargetTemplateLocalPodman{ContainerTemplate: container}
	c := worktreeTestsController(config, session)

	asked, answer := make(chan struct{}), make(chan struct{})
	var once sync.Once
	stalled := &ctlTestExecutor{execute: func(*core.CommandSpec) (core.CommandOutput, error) {
		once.Do(func() { close(asked) })
		<-answer
		return core.CommandOutput{Stdout: []byte("[]")}, nil
	}}
	type checked struct {
		missing bool
		err     error
	}
	result := make(chan checked, 1)
	go func() {
		missing, err := c.ConfirmedTargetMissing(t.Context(), session.ID, stalled)
		result <- checked{missing, err}
	}()
	<-asked

	backend, err := targets.BackendLocator(session.Target, &session, &c.Config)
	requireNoError(t, err)
	parked, err := targets.ParkedContainerOf(&backend, session.ID)
	requireNoError(t, err)
	inspected := make(chan error, 1)
	go func() {
		_, err := parked.StateWithoutExec(&ctlTestExecutor{execute: func(*core.CommandSpec) (core.CommandOutput, error) {
			return core.CommandOutput{Stdout: []byte("[]")}, nil
		}})
		inspected <- err
	}()
	select {
	case err := <-inspected:
		requireNoError(t, err)
	case <-time.After(10 * time.Second):
		t.Fatal("a stalled missing-target check holds the container recovery lock")
	}
	close(answer)
	if got := <-result; got.err != nil || !got.missing {
		t.Fatalf("the check of a container the engine says is gone: missing=%v err=%v", got.missing, got.err)
	}
}

func TestClassifyTargetLossAfterPodmanRemoval(t *testing.T) {
	const id = "0123456789abcdef0123456789abcdef"
	c := StoppedPodmanCleanupController(id)
	foreign := podmanListing(t, id, "fedcba9876543210fedcba9876543210", "removing")
	got, err := ClassifyTargetLoss(&c, id, podmanLossProbe(t, foreign))
	if got != nil || !errors.Is(err, targets.ErrContainerOwnerMismatch) {
		t.Errorf("foreign removing container classified as %T, error %v, want unknown with an ownership error", got, err)
	}
	for _, status := range []int{1, 125} {
		got, err := ClassifyTargetLoss(&c, id, preflightProbe(status))
		if got != nil || err == nil || !strings.Contains(err.Error(), "unreachable") {
			t.Errorf("listing status %d: classification %T, error %v, want unknown with unreachable engine", status, got, err)
		}
	}
	for _, status := range []int{3, 4, 127} {
		failed := core.CommandOutput{Status: status, Stderr: []byte("could not run podman")}
		got, err := ClassifyTargetLoss(&c, id, podmanLossProbe(t, failed))
		if got != nil || err == nil || !strings.Contains(err.Error(), fmt.Sprintf("status %d: could not run podman", status)) {
			t.Errorf("listing status %d: classification %T, error %v, want the command failure", status, got, err)
		}
	}
}

func TestCleanupPreparedMoveDestinationKeepsRevokedGrantRemoved(t *testing.T) {
	if !isolatedEnvironmentChild(t, "MJ_TEST_MOVE_RELEASE_GRANTS") {
		return
	}
	installIsolatedWriter(t)
	owner := boxSession(t)
	requireNoError(t, store.SaveSession(&owner))
	// Retry after retirement so cleanup needs no connection to the host.
	env, err := store.SessionEnvironment(owner.ID)
	requireNoError(t, err)
	_, _, err = store.BeginEnvironmentRetirement(env.ID)
	requireNoError(t, err)
	requireNoError(t, store.FinishEnvironmentRetirement(env.ID))

	op := sampleCurrentOp(core.MovePhaseCapturing)
	op.Selection.SessionID = owner.ID
	op.PreparedDestination = &core.PreparedMoveDestination{Runtime: core.TargetRuntimeSettingsFromTemplate(core.TargetTemplateLocalBare{}), State: core.PreparedDestinationStateAdopted{Target: owner.Target}}
	op.GrantedKeys = []core.GrantedMoveKey{tdKey("revoked"), tdKey("remaining")}
	requireNoError(t, store.SaveMoveOperation(&op))
	stale, err := store.LoadMoveOperation(owner.ID)
	requireNoError(t, err)
	if stale == nil || len(stale.GrantedKeys) != 2 {
		t.Fatal("expected both grants before revocation")
	}
	removed, err := store.RemoveRevokedMoveGrantedKeys(owner.ID, op.GrantedKeys[:1], now(), false)
	requireNoError(t, err)
	if !reflect.DeepEqual(removed, op.GrantedKeys[:1]) {
		t.Fatalf("removed grants = %+v, want only the revoked grant", removed)
	}
	// A stale duplicate of the same revocation, a grant the Move never held,
	// and a session without a Move each remove nothing.
	for name, call := range map[string]struct {
		session string
		keys    []core.GrantedMoveKey
	}{
		"stale duplicate": {owner.ID, append(slices.Clone(op.GrantedKeys[:1]), op.GrantedKeys[:1]...)},
		"unheld grant":    {owner.ID, []core.GrantedMoveKey{tdKey("unheld")}},
		"no Move":         {"no-such-session", op.GrantedKeys[:1]},
	} {
		got, err := store.RemoveRevokedMoveGrantedKeys(call.session, call.keys, now(), false)
		requireNoError(t, err)
		if got != nil {
			t.Errorf("%s removed %+v, want nil", name, got)
		}
	}
	permit, err := store.WorkerTestPermit(t.Context(), owner.ID, "Move rollback")
	requireNoError(t, err)
	defer permit.Release()
	c := Controller{Config: core.DefaultConfig()}
	requireNoError(t, c.CleanupPreparedMoveDestination(permit.ScopeBlocking(t.Context()), stale, newControlledExecutor(nil, false)))

	check := func(source string, got *core.MoveOperation) {
		t.Helper()
		if got == nil || got.PreparedDestination == nil {
			t.Fatalf("%s missing prepared destination", source)
		}
		if _, released := got.PreparedDestination.State.(core.PreparedDestinationStateReleased); !released {
			t.Errorf("%s destination = %#v, want Released", source, got.PreparedDestination.State)
		}
		if !reflect.DeepEqual(got.GrantedKeys, op.GrantedKeys[1:]) {
			t.Errorf("%s grants = %+v, want only remaining", source, got.GrantedKeys)
		}
	}
	published, err := store.LoadMoveOperation(owner.ID)
	requireNoError(t, err)
	check("writer", published)
	db, err := openTestStoreDB()
	requireNoError(t, err)
	defer db.Close()
	var raw []byte
	requireNoError(t, db.QueryRow("SELECT operation_json FROM session_moves WHERE session_id=?", owner.ID).Scan(&raw))
	var durable core.MoveOperation
	requireNoError(t, json.Unmarshal(raw, &durable))
	check("SQLite", &durable)
}

func TestPrepareCheckpointWorkerRefusesStoppingOrUpgradingContainer(t *testing.T) {
	if !isolatedEnvironmentChild(t, "MJ_TEST_CHECKPOINT_CONTAINER_REFUSAL") {
		return
	}
	installIsolatedWriter(t)
	const id = "0123456789abcdef0123456789abcdef"
	c := StoppedPodmanCleanupController(id)
	session := c.State.Sessions.IndexMut(id)
	session.State = core.SessionStateRunning
	requireNoError(t, store.SaveSession(session))
	child := store.CheckpointTestSession("fedcba9876543210fedcba9876543210")
	target := session.Target.(core.TargetLocatorLocalPodman)
	target.BorrowedFrom = &session.ID
	child.Target = target
	relation := failedSubagentRelation(child.ID)
	relation.ParentSessionID = id
	requireNoError(t, store.SaveSubagentSession(&child, &relation))
	c.State.EnvironmentOwners.Insert(child.ID, id)
	c.State.Sessions.Insert(child.ID, child)

	const (
		list  = "check for Mjolnir session container"
		probe = "probe running Mjolnir session container"
		root  = "probe Mjolnir worker root"
	)
	check := func(t *testing.T, sessionID, state string, want error, commands ...string) {
		t.Helper()
		stale := state == "stale-running"
		if stale {
			state = "running"
		}
		executor := &ctlTestExecutor{execute: func(cmd *core.CommandSpec) (core.CommandOutput, error) {
			if len(commands) == 0 || commands[0] != cmd.Purpose {
				t.Fatalf("unexpected command %q, remaining commands %v", cmd.Purpose, commands)
			}
			commands = commands[1:]
			switch cmd.Purpose {
			case list:
				return podmanListing(t, id, id, state), nil
			case root:
				return core.CommandOutput{Stdout: []byte("absent")}, nil
			case probe:
				if stale {
					return core.CommandOutput{Status: 255, Stderr: []byte("Error: OCI runtime error: crun: container not running")}, nil
				}
			}
			return core.CommandOutput{}, nil
		}}
		prepared := c.PrepareCheckpointWorker(sessionID, nil, executor)
		if len(commands) != 0 {
			t.Fatalf("missed commands %v, prepared worker = %+v", commands, prepared)
		}
		if want == nil && prepared == nil {
			return // No worker root to pin.
		}
		if prepared == nil || want == nil || !errors.Is(prepared.Err, want) {
			t.Fatalf("prepared worker = %+v, want %v", prepared, want)
		}
	}
	t.Run("stopping", func(t *testing.T) {
		check(t, id, "stopping", targets.ErrContainerNeedsRecovery, list)
	})
	t.Run("stale-running", func(t *testing.T) {
		check(t, id, "stale-running", targets.ErrContainerNeedsRecovery, list, probe)
	})

	_, err := store.BeginContainerUpgrade(id, "upgrade-test", new(atomic.Bool), targets.ContainerUpgradeTestPlan(id), nil)
	requireNoError(t, err)
	commit, err := store.TryCommitContainerUpgrade(id, "upgrade-test", nil)
	requireNoError(t, err)
	if commit.IsCommitted() {
		t.Fatal("upgrade committed while the borrower was running")
	}
	t.Run("pending-running-borrower", func(t *testing.T) {
		check(t, child.ID, "running", nil, list, probe, root)
	})
	t.Run("pending-stopped-owner", func(t *testing.T) {
		check(t, id, "exited", core.BorrowRefusalContainerUpgrading{}, list)
	})

	child.State = core.SessionStateParked
	requireNoError(t, store.SaveSession(&child))
	c.State.Sessions.Insert(child.ID, child)
	commit, err = store.TryCommitContainerUpgrade(id, "upgrade-test", nil)
	requireNoError(t, err)
	if !commit.IsCommitted() {
		t.Fatalf("upgrade still waiting after parking the borrower: %+v", commit)
	}
	t.Run("committed-running", func(t *testing.T) {
		check(t, child.ID, "running", core.BorrowRefusalContainerUpgrading{})
	})
}

func TestCatalogEnvironmentRetirement(t *testing.T) {
	if !inIsolatedStore(t) {
		return
	}
	installIsolatedWriter(t)
	for i, path := range []string{"normal", "loss", "preserve", "absent"} {
		t.Run(path, func(t *testing.T) {
			id := fmt.Sprintf("%032x", i+1)
			c := StoppedPodmanCleanupController(id)
			session := c.State.Sessions.IndexMut(id)
			session.State = core.SessionStateRunning
			requireNoError(t, store.SaveSession(session))
			env, err := store.SessionEnvironment(id)
			requireNoError(t, err)
			backend, err := targets.BackendLocator(session.Target, session, &c.Config)
			requireNoError(t, err)
			other := backend
			other.ContainerID = "other"
			a := workerstaging.CatalogCacheFor(&backend).WithEnvironment(env.ID)
			b := workerstaging.CatalogCacheFor(&other)
			local := workerstaging.SharedCatalogCache{}
			a.Store("one", "key", "a")
			a.Store("two", "second", "a")
			b.WithEnvironment("other").Store("one", "key", "b")
			local.Store("one", "key", "local")
			check := func(present bool) {
				t.Helper()
				reused := workerstaging.CatalogCacheFor(&backend)
				for profile, key := range map[string]string{"one": "key", "two": "second"} {
					if body, ok := reused.Load(profile, key); ok != present || ok && body != "a" {
						t.Fatalf("%s: got %q, %v, want present=%v", profile, body, ok, present)
					}
				}
				if body, _ := b.Load("one", "key"); body != "b" {
					t.Fatal("lost unrelated runtime catalog")
				}
				if body, _ := local.Load("one", "key"); body != "local" {
					t.Fatal("lost local catalog")
				}
			}
			executor := newControlledExecutor(nil, false)
			failed := &ctlTestExecutor{execute: func(cmd *core.CommandSpec) (core.CommandOutput, error) {
				if cmd.Purpose == "remove exact stopped Podman session container" || path != "absent" && cmd.Purpose == "confirm exact Podman session resources are absent" {
					return core.CommandOutput{}, errors.New("engine unavailable")
				}
				return executor.run(cmd)
			}}
			if path == "normal" {
				child := store.CheckpointTestSession("fedcba9876543210fedcba9876543210")
				target := session.Target.(core.TargetLocatorLocalPodman)
				target.BorrowedFrom = &session.ID
				child.Target = target
				relation := failedSubagentRelation(child.ID)
				relation.ParentSessionID = id
				requireNoError(t, store.SaveSubagentSession(&child, &relation))
				requireNoError(t, store.WorkerTestScope(t.Context(), child.ID, func(ctx context.Context) error { return stopBorrower(ctx, child.ID, &c.Config, executor) }))
				check(true)
				err = store.WorkerTestScope(t.Context(), id, func(ctx context.Context) error {
					return retireSessionEnvironment(ctx, session, &c.Config, failed, BranchDispositionKeep)
				})
				if err == nil || !strings.Contains(err.Error(), "engine unavailable") {
					t.Fatalf("failed teardown: %v", err)
				}
				check(true)
			}
			requireNoError(t, store.WorkerTestScope(t.Context(), id, func(ctx context.Context) error {
				switch path {
				case "loss":
					loss := ConfirmedTargetLoss{target: session.Target, machineID: session.MachineID, targetTemplateID: session.TargetTemplateID}
					_, _, err := retireOwnedEnvironmentWithLoss(ctx, *env, &c.Config, executor, BranchDispositionKeep, CheckoutDispositionRemove, cloneRetirementPrerequisiteNone, &loss)
					return err
				case "absent":
					return retireSessionEnvironment(ctx, session, &c.Config, failed, BranchDispositionKeep)
				case "preserve":
					return removeRuntimePreservingWorkspace(ctx, session, &c.Config, executor)
				default:
					return retireSessionEnvironment(ctx, session, &c.Config, executor, BranchDispositionKeep)
				}
			}))
			check(false)
		})
	}
}
