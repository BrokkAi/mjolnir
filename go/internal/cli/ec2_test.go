// Port of the `tests` module of mj-cli/src/ec2.rs. Each test that needs the
// AWS HTTP fixture and fake host run in a child process of the test binary (see
// ec2_fixture_host_test.go), as in Rust; the parent only checks that the
// child passed.

package cli

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/BrokkAi/acp-go/jsonvalue"

	"github.com/BrokkAi/mjolnir/go/internal/controller"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

// ec2TestCommand is a command that runs with the environment of this process
// and these variables added.
func ec2TestCommand(program string, arguments, environment []string) *exec.Cmd {
	command := exec.Command(program, arguments...)
	command.Env = append(os.Environ(), environment...)
	return command
}

func ec2TestCreateArgs() ec2CommandCreate {
	return ec2CommandCreate{
		instanceType: []string{"c8id.16xlarge"},
		runtime:      ec2RuntimePodman,
		cpus:         pointer(uint32(16)),
		memoryGiB:    pointer(uint32(32)),
		zone:         []string{"us-east-1a"},
		name:         pointer("builder"),
		sshCIDR:      pointer("192.0.2.3/32"),
		diskGiB:      pointer(uint32(200)),
		json:         true,
	}
}

// ec2TestDestroy is `destroy` of a host selector with default AWS options.
func ec2TestDestroy(root, host string, forget bool) error {
	return ec2Destroy(ec2CommandDestroy{forgetUncertain: forget, host: host}, root)
}

// ec2TestLatest is the last of the records (`records(&root).unwrap().pop().unwrap()`).
func ec2TestLatest(t *testing.T, root string) ec2Record {
	t.Helper()
	saved, err := ec2Records(root)
	check(t, err)
	if len(saved) == 0 {
		t.Fatal("there is no record")
	}
	return saved[len(saved)-1]
}

func ec2TestRecords(t *testing.T, root string) []ec2Record {
	t.Helper()
	saved, err := ec2Records(root)
	check(t, err)
	return saved
}

func TestEc2AutoReplaceRejectsUnsupportedHosts(t *testing.T) {
	for _, tc := range []struct {
		spot    bool
		runtime ec2Runtime
	}{{false, ec2RuntimePodman}, {true, ec2RuntimeNitro}} {
		args := ec2TestCreateArgs()
		args.autoReplace, args.spot, args.runtime = true, tc.spot, tc.runtime
		if err := ec2Create(args, t.TempDir()); err == nil || !strings.Contains(err.Error(), "--auto-replace") {
			t.Fatalf("spot=%v runtime=%s: %v", tc.spot, tc.runtime, err)
		}
	}
}

func TestEc2FindRecordSelectsConfiguredOperation(t *testing.T) {
	if ec2FixtureChild(t, "") {
		return
	}
	root := core.Ec2RecordsDir()
	check(t, ec2Create(ec2TestCreateArgs(), root))
	current := ec2TestLatest(t, root)
	other, err := ec2NewRecord(current.Target, current.Region, current.AwsProfile, nil)
	check(t, err)
	check(t, ec2SaveAttempt(&other, root))
	found, err := ec2FindRecord(root, current.Target)
	check(t, err)
	if found == nil || found.Operation != current.Operation {
		t.Fatalf("target selected %+v", found)
	}
	found, err = ec2FindRecord(root, other.Operation)
	check(t, err)
	if found == nil || found.Operation != other.Operation {
		t.Fatalf("operation selected %+v", found)
	}
}

func TestEc2DestroyRemovesInFlightStandby(t *testing.T) {
	if ec2FixtureChild(t, "") {
		return
	}
	root := core.Ec2RecordsDir()
	check(t, ec2Create(ec2TestCreateArgs(), root))
	record := ec2TestLatest(t, root)
	job := "job:0"
	record.ReplacementJobID = &job
	check(t, record.Save(root))
	writer := store.InstallIsolatedTestWriter()
	defer writer.Shutdown()
	stamp := time.Now().UTC().Format(time.RFC3339Nano)
	row := core.Ec2HostReplacementRecord{TargetName: record.Target, ReplacementID: "job", OldOperation: strings.Repeat("a", 32), CurrentAttemptOperation: &record.Operation, Phase: core.Ec2ReplacementPhasePreprovisioning, StartedAt: stamp, UpdatedAt: stamp}
	if _, claimed, err := store.ClaimEc2HostReplacement(row); err != nil || !claimed {
		t.Fatalf("claim: %v %v", claimed, err)
	}
	dir, err := record.Directory(root)
	check(t, err)
	check(t, ec2TestDestroy(root, record.Operation, false))
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatalf("destroyed standby remains: %v", err)
	}
}

func TestEc2DestroyPreservesTerminationProof(t *testing.T) {
	if ec2FixtureChild(t, "") {
		return
	}
	root := core.Ec2RecordsDir()
	check(t, ec2Create(ec2TestCreateArgs(), root))
	record := ec2TestLatest(t, root)
	check(t, store.InstallIsolatedTestWriter().Shutdown())
	check(t, ec2TestDestroy(root, record.Operation, false))
	dir, err := record.Directory(root)
	check(t, err)
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatalf("operation directory remains: %v", err)
	}
	instance, found, err := store.LoadEc2TerminatedOperation(record.Operation)
	check(t, err)
	if !found || instance.InstanceID != "i-test" {
		t.Fatalf("destroyed operation did not retain recorded loss evidence: %+v, %v", instance, found)
	}
}

// ec2TestInventory is the rows `inventory` returns for the default AWS
// options.
func ec2TestInventory(t *testing.T, root string) ([]jsonvalue.Object, bool) {
	t.Helper()
	rows, complete, err := ec2Inventory(ec2CommandList{json: true}, root)
	check(t, err)
	return rows, complete
}

// ec2TestMustFail is the error of a call that must fail
// (`.unwrap_err()`). A caller that only needs the failure discards it.
func ec2TestMustFail(t *testing.T, err error) error {
	t.Helper()
	if err == nil {
		t.Fatal("expected an error")
	}
	return err
}

// ec2TestPath is `value[keys[0]][keys[1]]...`.
func ec2TestPath(value any, keys ...string) any {
	for _, key := range keys {
		value = valueMember(value, key)
	}
	return value
}

// ec2TestInstanceState is the state name of the instance the AWS fixture
// holds.
func ec2TestInstanceState(t *testing.T, bin string) any {
	t.Helper()
	return ec2TestPath(ec2FixtureJSON(t, filepath.Join(bin, "instance.json")), "State", "Name")
}

// ec2TestFirstCall is the first recorded call of an operation.
func ec2TestFirstCall(t *testing.T, calls []jsonvalue.Object, operation string) jsonvalue.Object {
	t.Helper()
	for _, call := range calls {
		if valueIs(valueMember(call, "operation"), operation) {
			return call
		}
	}
	t.Fatalf("no call of %s was recorded", operation)
	return nil
}

// ec2TestCallsOf is the recorded calls of an operation.
func ec2TestCallsOf(calls []jsonvalue.Object, operation string) []jsonvalue.Object {
	var found []jsonvalue.Object
	for _, call := range calls {
		if valueIs(valueMember(call, "operation"), operation) {
			found = append(found, call)
		}
	}
	return found
}

// ec2TestParsedCreate is the `ec2 create` command of a command line.
func ec2TestParsedCreate(t *testing.T, arguments ...string) ec2CommandCreate {
	t.Helper()
	parsed, err := parseCommandLine(arguments)
	check(t, err)
	ec2, ok := parsed.command.(commandEc2)
	if !ok {
		t.Fatalf("expected EC2 create command, got %T", parsed.command)
	}
	create, ok := ec2.args.command.(ec2CommandCreate)
	if !ok {
		t.Fatalf("expected EC2 create command, got %T", ec2.args.command)
	}
	return create
}

func ec2TestConfig(t *testing.T) core.Config {
	t.Helper()
	config, err := core.ConfigLoad()
	check(t, err)
	return config
}

func ec2TestSSHMachine(t *testing.T, config core.Config, name string) core.MachineSsh {
	t.Helper()
	machine, ok := config.Machines[core.MachineID(name)].(core.MachineSsh)
	if !ok {
		t.Fatalf("missing SSH machine %s", name)
	}
	return machine
}

func ec2TestExpectInstanceState(t *testing.T, bin, state string) {
	t.Helper()
	if got := ec2TestInstanceState(t, bin); !valueIs(got, state) {
		t.Fatalf("instance state %v, want %s", got, state)
	}
}

func TestSpotLaunchInventoryAndDestroyCancelRequest(t *testing.T) {
	if ec2FixtureChild(t, "") {
		return
	}
	fixture := ec2FixtureDirectory(t)
	root := core.Ec2RecordsDir()
	args := ec2TestCreateArgs()
	args.spot = true
	args.autoReplace = true
	args.spotMaxPrice = pointer("1.23")
	check(t, ec2Create(args, root))
	record := ec2TestLatest(t, root)
	if !record.AutoReplace || record.LaunchSpec == nil || record.LaunchSpec.CreatedZone != "us-east-1a" || record.LaunchSpec.SSHCIDR == nil || record.EipAllocationID == nil || record.EipAllocationPending || !record.HostReady {
		t.Fatalf("incomplete durable launch state: %+v", record)
	}
	calls := ec2FixtureCalls(t, filepath.Join(fixture, "bin"))
	launch := ec2TestFirstCall(t, calls, "run-instances")
	if got := ec2TestPath(launch, "request", "InstanceMarketOptions", "MarketType"); !valueIs(got, "spot") {
		t.Fatalf("market type %v", got)
	}
	if got := ec2TestPath(launch, "request", "InstanceMarketOptions", "SpotOptions", "SpotInstanceType"); !valueIs(got, "one-time") {
		t.Fatalf("spot instance type %v", got)
	}
	if got := ec2TestPath(launch, "request", "InstanceMarketOptions", "SpotOptions", "MaxPrice"); !valueIs(got, "1.23") {
		t.Fatalf("max price %v", got)
	}
	if got := ec2TestPath(launch, "request", "InstanceMarketOptions", "SpotOptions", "InstanceInterruptionBehavior"); !valueIs(got, "terminate") {
		t.Fatalf("interruption behavior %v", got)
	}
	specifications, ok := valueArray(ec2TestPath(launch, "request", "TagSpecifications"))
	if !ok {
		t.Fatal("the launch has no tag specifications")
	}
	if !slices.ContainsFunc(specifications, func(specification any) bool {
		return valueIs(valueMember(specification, "ResourceType"), "spot-instances-request")
	}) {
		t.Fatal("the spot request is not tagged")
	}
	rows, _ := ec2TestInventory(t, root)
	if !valueIs(valueMember(rows[0], "market"), "spot") {
		t.Fatalf("market %v", valueMember(rows[0], "market"))
	}
	if saved := ec2TestRecords(t, root); saved[0].SpotRequestID == nil || *saved[0].SpotRequestID != "sir-test" {
		t.Fatalf("spot request %v", saved[0].SpotRequestID)
	}
	ec2FixtureWrite(t, filepath.Join(fixture, "bin", "hide-spot"), "")
	check(t, ec2TestDestroy(root, "builder", false))
	if ec2FixtureExists(filepath.Join(fixture, "bin", "spot.json")) {
		t.Fatal("the spot request was not cancelled")
	}
}

func TestSpotLostLaunchResponseIsCleanableByOperation(t *testing.T) {
	if ec2FixtureChild(t, "") {
		return
	}
	fixture := ec2FixtureDirectory(t)
	bin := filepath.Join(fixture, "bin")
	root := core.Ec2RecordsDir()
	ec2FixtureWrite(t, filepath.Join(bin, "lost-launch-response"), "")
	args := ec2TestCreateArgs()
	args.spot = true
	_ = ec2TestMustFail(t, ec2Create(args, root))
	record := ec2TestLatest(t, root)
	if !record.Spot || record.InstanceID != nil {
		t.Fatalf("record spot %v instance %v", record.Spot, record.InstanceID)
	}
	launch := ec2TestFirstCall(t, ec2FixtureCalls(t, bin), "run-instances")
	options, _ := ec2TestPath(launch, "request", "InstanceMarketOptions", "SpotOptions").(jsonvalue.Object)
	if _, found := options.Get("MaxPrice"); found {
		t.Fatal("the launch named a maximum price")
	}
	check(t, ec2TestDestroy(root, record.Operation, false))
	if ec2FixtureExists(filepath.Join(bin, "spot.json")) {
		t.Fatal("the spot request was not cancelled")
	}
	ec2TestExpectInstanceState(t, bin, "terminated")
}

func TestDefinitiveLaunchRejectionsRemainCleanable(t *testing.T) {
	if ec2FixtureChild(t, "") {
		return
	}
	fixture := ec2FixtureDirectory(t)
	bin := filepath.Join(fixture, "bin")
	root := core.Ec2RecordsDir()
	for _, spot := range []bool{false, true} {
		for _, code := range []string{"UnauthorizedOperation", "InvalidParameterValue"} {
			ec2FixtureWrite(t, filepath.Join(bin, "errors.json"), string(ec2Marshal(t, []any{
				ec2Object("operation", "run-instances", "code", code, "message", "rejected"),
			})))
			args := ec2TestCreateArgs()
			args.spot = spot
			_ = ec2TestMustFail(t, ec2Create(args, root))
			record := ec2TestLatest(t, root)
			if record.LaunchUncertain {
				t.Fatalf("%s spot=%v", code, spot)
			}
			ec2FixtureRemove(t, filepath.Join(bin, "errors.json"))
			check(t, ec2TestDestroy(root, record.Operation, false))
			if ec2FixtureExists(filepath.Join(bin, "group.json")) || ec2FixtureExists(filepath.Join(bin, "key.json")) {
				t.Fatalf("%s spot=%v left its resources", code, spot)
			}
		}
	}
}

func TestUncertainLaunchRetainsRecordUntilDiscoveryOrExplicitForget(t *testing.T) {
	if ec2FixtureChild(t, "") {
		return
	}
	fixture := ec2FixtureDirectory(t)
	bin := filepath.Join(fixture, "bin")
	root := core.Ec2RecordsDir()
	// "tags" resolves the spot request by its tags, "instance" by the
	// request ID on an instance found only by client token.
	for _, mode := range []string{"tags", "instance", "forget"} {
		forget := mode == "forget"
		ec2FixtureWrite(t, filepath.Join(bin, "lost-launch-response"), "")
		args := ec2TestCreateArgs()
		args.spot = true
		_ = ec2TestMustFail(t, ec2Create(args, root))
		record := ec2TestLatest(t, root)
		ec2FixtureWrite(t, filepath.Join(bin, "hide-instances"), "")
		ec2FixtureWrite(t, filepath.Join(bin, "hide-spot"), "")
		err := ec2TestMustFail(t, ec2TestDestroy(root, record.Operation, false))
		if !strings.Contains(err.Error(), "uncertain") {
			t.Fatalf("%s: %v", mode, err)
		}
		directory, err := record.Directory(root)
		check(t, err)
		if !ec2FixtureExists(directory) {
			t.Fatalf("%s: the record's directory is gone", mode)
		}
		rows, _ := ec2TestInventory(t, root)
		if !valueIs(valueMember(rows[0], "client_token"), record.Operation) {
			t.Fatalf("%s: client token %v", mode, valueMember(rows[0], "client_token"))
		}
		if !valueIs(valueMember(rows[0], "state"), "uncertain launch") {
			t.Fatalf("%s: state %v", mode, valueMember(rows[0], "state"))
		}
		switch mode {
		case "instance":
			ec2FixtureWrite(t, filepath.Join(bin, "hide-tagged"), "")
			ec2FixtureRemove(t, filepath.Join(bin, "hide-instances"))
			// Termination is confirmed before a later step fails, so the
			// retry proceeds after EC2 stops listing the terminated VM.
			ec2FixtureWrite(t, filepath.Join(bin, "fail-group-delete"), "")
			_ = ec2TestMustFail(t, ec2TestDestroy(root, record.Operation, false))
			if ec2TestRecords(t, root)[0].LaunchUncertain {
				t.Fatal("the confirmed termination left the launch uncertain")
			}
			ec2FixtureRemove(t, filepath.Join(bin, "fail-group-delete"))
			ec2FixtureWrite(t, filepath.Join(bin, "hide-instances"), "")
		case "tags":
			ec2FixtureRemove(t, filepath.Join(bin, "hide-spot"))
			_ = ec2TestMustFail(t, ec2TestDestroy(root, record.Operation, false))
			if !ec2TestRecords(t, root)[0].SpotRequestResolved {
				t.Fatal("the spot request was not resolved")
			}
			if ec2FixtureExists(filepath.Join(bin, "spot.json")) {
				t.Fatal("the spot request was not cancelled")
			}
			ec2FixtureWrite(t, filepath.Join(bin, "hide-tagged"), "")
			ec2FixtureRemove(t, filepath.Join(bin, "hide-instances"))
		default:
			ec2FixtureRemove(t, filepath.Join(bin, "hide-instances"))
			ec2FixtureRemove(t, filepath.Join(bin, "hide-spot"))
		}
		check(t, ec2TestDestroy(root, record.Operation, forget))
		if mode == "instance" {
			ec2FixtureRemove(t, filepath.Join(bin, "hide-instances"))
			ec2FixtureRemove(t, filepath.Join(bin, "hide-spot"))
			if ec2FixtureExists(filepath.Join(bin, "spot.json")) {
				t.Fatal("the spot request was not cancelled")
			}
		}
		if !forget {
			ec2FixtureRemove(t, filepath.Join(bin, "hide-tagged"))
		}
		if forget {
			if !ec2FixtureExists(filepath.Join(bin, "spot.json")) {
				t.Fatal("forgetting deleted the spot request")
			}
			ec2FixtureRemove(t, filepath.Join(bin, "spot.json"))
			ec2FixtureRemove(t, filepath.Join(bin, "key.json"))
			ec2FixtureRemove(t, filepath.Join(bin, "group.json"))
		}
		ec2FixtureRemove(t, filepath.Join(bin, "instance.json"))
		ec2FixtureRemove(t, filepath.Join(bin, "lost-launch-response"))
	}
}

func TestDestroyRetainsAnAcknowledgedInstanceEc2DoesNotList(t *testing.T) {
	if ec2FixtureChild(t, "") {
		return
	}
	fixture := ec2FixtureDirectory(t)
	bin := filepath.Join(fixture, "bin")
	root := core.Ec2RecordsDir()
	check(t, ec2Create(ec2TestCreateArgs(), root))
	check(t, store.InstallIsolatedTestWriter().Shutdown())
	// RunInstances acknowledged i-test, but neither the operation tags nor
	// the instance ID are visible yet.
	ec2FixtureWrite(t, filepath.Join(bin, "hide-instances"), "")
	err := ec2TestMustFail(t, ec2TestDestroy(root, "builder", false))
	if !strings.Contains(err.Error(), "not visible in EC2") {
		t.Fatalf("%v", err)
	}
	record := ec2TestLatest(t, root)
	if !record.InstanceMissing || record.InstanceTerminated {
		t.Fatalf("missing %v terminated %v", record.InstanceMissing, record.InstanceTerminated)
	}
	directory, err := record.Directory(root)
	check(t, err)
	if !ec2FixtureExists(directory) {
		t.Fatal("the record's directory is gone")
	}
	if !ec2FixtureExists(filepath.Join(bin, "group.json")) || !ec2FixtureExists(filepath.Join(bin, "key.json")) {
		t.Fatal("the cloud resources were deleted")
	}
	ec2TestExpectInstanceState(t, bin, "running")
	rows, _ := ec2TestInventory(t, root)
	if !valueIs(valueMember(rows[0], "state"), "instance not visible; retry destroy") {
		t.Fatalf("state %v", valueMember(rows[0], "state"))
	}

	if found, err := store.IsEc2OperationTerminated(record.Operation); err != nil || found {
		t.Fatalf("unconfirmed instance recorded as terminated: %v %v", found, err)
	}
	// The next destroy falls back to the acknowledged instance ID while
	// the operation-tag inventory still lags.
	ec2FixtureRemove(t, filepath.Join(bin, "hide-instances"))
	ec2FixtureWrite(t, filepath.Join(bin, "hide-tagged"), "")
	check(t, ec2TestDestroy(root, "builder", false))
	if found, err := store.IsEc2OperationTerminated(record.Operation); err != nil || !found {
		t.Fatalf("missing termination after destroy: %v %v", found, err)
	}
	if len(ec2TestRecords(t, root)) != 0 {
		t.Fatal("the record remains")
	}
	if ec2FixtureExists(filepath.Join(bin, "group.json")) || ec2FixtureExists(filepath.Join(bin, "key.json")) {
		t.Fatal("the cloud resources remain")
	}
	ec2TestExpectInstanceState(t, bin, "terminated")
}

func TestEc2DestroyPreservesKeysOnConflictingTermination(t *testing.T) {
	if ec2FixtureChild(t, "") {
		return
	}
	root := core.Ec2RecordsDir()
	check(t, ec2Create(ec2TestCreateArgs(), root))
	record := ec2TestLatest(t, root)
	check(t, store.InstallIsolatedTestWriter().Shutdown())
	check(t, store.RecordEc2Termination(store.Ec2TerminatedOperationRecord{Operation: record.Operation, InstanceID: "i-other"}))
	// Earlier builds did not mark acknowledged launches. Empty inventory
	// for those records is accepted and must survive a failed store write.
	record.LaunchAcknowledged = false
	check(t, record.Save(root))
	ec2FixtureWrite(t, filepath.Join(ec2FixtureDirectory(t), "bin", "hide-instances"), "")
	err := ec2TestMustFail(t, ec2TestDestroy(root, record.Operation, false))
	if !strings.Contains(err.Error(), "conflicting EC2") || !ec2TestLatest(t, root).InstanceTerminated {
		t.Fatalf("missing durable progress: %v", err)
	}
	if _, err := os.Stat(filepath.Join(root, record.Operation, "id_ed25519")); err != nil {
		t.Fatal(err)
	}
	cfg, err := core.ConfigLoad()
	check(t, err)
	if cfg.Machines["builder"] == nil {
		t.Fatal("removed configuration before recording termination")
	}
}

func TestConfirmedTerminationSurvivesEc2DroppingTheInstanceFromInventory(t *testing.T) {
	if ec2FixtureChild(t, "") {
		return
	}
	fixture := ec2FixtureDirectory(t)
	bin := filepath.Join(fixture, "bin")
	root := core.Ec2RecordsDir()
	check(t, ec2Create(ec2TestCreateArgs(), root))
	check(t, store.InstallIsolatedTestWriter().Shutdown())
	// Termination succeeds, but a later cleanup step fails.
	ec2FixtureWrite(t, filepath.Join(bin, "fail-group-delete"), "")
	err := ec2TestMustFail(t, ec2TestDestroy(root, "builder", false))
	if !strings.Contains(err.Error(), "in use") {
		t.Fatalf("%v", err)
	}
	record := ec2TestLatest(t, root)
	if !record.InstanceTerminated || record.InstanceMissing {
		t.Fatalf("terminated %v missing %v", record.InstanceTerminated, record.InstanceMissing)
	}
	if term, found, err := store.LoadEc2TerminatedOperation(record.Operation); err != nil || !found || term.InstanceID != "i-test" {
		t.Fatalf("termination not recorded before ancillary cleanup failure: %+v found=%v err=%v", term, found, err)
	}
	ec2TestExpectInstanceState(t, bin, "terminated")

	// EC2 stops listing the terminated instance; the saved confirmation,
	// not its inventory, must let the retry release the rest.
	ec2FixtureWrite(t, filepath.Join(bin, "hide-instances"), "")
	ec2FixtureRemove(t, filepath.Join(bin, "fail-group-delete"))
	check(t, ec2TestDestroy(root, "builder", false))
	if len(ec2TestRecords(t, root)) != 0 {
		t.Fatal("the record remains")
	}
	if ec2FixtureExists(filepath.Join(bin, "group.json")) || ec2FixtureExists(filepath.Join(bin, "key.json")) {
		t.Fatal("the cloud resources remain")
	}
}

func TestForgetUncertainAcceptsAnInstanceEc2DidNotList(t *testing.T) {
	if ec2FixtureChild(t, "") {
		return
	}
	fixture := ec2FixtureDirectory(t)
	bin := filepath.Join(fixture, "bin")
	root := core.Ec2RecordsDir()
	check(t, ec2Create(ec2TestCreateArgs(), root))
	check(t, store.InstallIsolatedTestWriter().Shutdown())
	op := ec2TestLatest(t, root).Operation
	// Forget never bypasses a normal record for a visible running host.
	err := ec2TestMustFail(t, ec2TestDestroy(root, "builder", true))
	if !strings.Contains(err.Error(), "did not list") {
		t.Fatalf("%v", err)
	}

	ec2FixtureWrite(t, filepath.Join(bin, "hide-instances"), "")
	_ = ec2TestMustFail(t, ec2TestDestroy(root, "builder", false))
	check(t, ec2TestDestroy(root, "builder", true))
	if len(ec2TestRecords(t, root)) != 0 {
		t.Fatal("the record remains")
	}
	if found, err := store.IsEc2OperationTerminated(op); err != nil || found {
		t.Fatalf("unexpected termination: %v %v", found, err)
	}
	// The explicit escape hatch deletes only the local record and keys.
	if !ec2FixtureExists(filepath.Join(bin, "group.json")) || !ec2FixtureExists(filepath.Join(bin, "key.json")) {
		t.Fatal("forgetting deleted the cloud resources")
	}
	ec2TestExpectInstanceState(t, bin, "running")
}

func TestForgetUncertainRefusesAnInstanceEc2ListsWithoutOperationTags(t *testing.T) {
	if ec2FixtureChild(t, "") {
		return
	}
	fixture := ec2FixtureDirectory(t)
	bin := filepath.Join(fixture, "bin")
	root := core.Ec2RecordsDir()
	check(t, ec2Create(ec2TestCreateArgs(), root))
	ec2FixtureWrite(t, filepath.Join(bin, "hide-instances"), "")
	_ = ec2TestMustFail(t, ec2TestDestroy(root, "builder", false))
	if !ec2TestRecords(t, root)[0].InstanceMissing {
		t.Fatal("the instance was not recorded as missing")
	}

	// The instance is visible by ID but its operation tags are not, so
	// cleanup still refuses to delete its key and configuration.
	ec2FixtureRemove(t, filepath.Join(bin, "hide-instances"))
	ec2FixtureWrite(t, filepath.Join(bin, "hide-tagged"), "")
	ec2FixtureWrite(t, filepath.Join(bin, "untag-instance"), "")
	err := ec2TestMustFail(t, ec2TestDestroy(root, "builder", false))
	if !strings.Contains(err.Error(), "restore its tags") {
		t.Fatalf("%v", err)
	}
	if ec2TestRecords(t, root)[0].InstanceMissing {
		t.Fatal("the instance is still recorded as missing")
	}
	// Listing the instance again must revoke the prior missing evidence
	// that would otherwise let --forget-uncertain bypass cleanup.
	err = ec2TestMustFail(t, ec2TestDestroy(root, "builder", true))
	if !strings.Contains(err.Error(), "did not list") {
		t.Fatalf("%v", err)
	}
	ec2TestExpectInstanceState(t, bin, "running")

	ec2FixtureRemove(t, filepath.Join(bin, "hide-tagged"))
	ec2FixtureRemove(t, filepath.Join(bin, "untag-instance"))
	check(t, ec2TestDestroy(root, "builder", false))
	if len(ec2TestRecords(t, root)) != 0 {
		t.Fatal("the record remains")
	}
}

func TestForgetUncertainRechecksAMissingInstanceEc2ListsAgain(t *testing.T) {
	if ec2FixtureChild(t, "") {
		return
	}
	fixture := ec2FixtureDirectory(t)
	bin := filepath.Join(fixture, "bin")
	root := core.Ec2RecordsDir()
	check(t, ec2Create(ec2TestCreateArgs(), root))
	ec2FixtureWrite(t, filepath.Join(bin, "hide-instances"), "")
	_ = ec2TestMustFail(t, ec2TestDestroy(root, "builder", false))
	if !ec2TestRecords(t, root)[0].InstanceMissing {
		t.Fatal("the instance was not recorded as missing")
	}

	// EC2 catches up after the failed destroy. Forget must not trust the
	// now-stale missing flag and drop a running VM's only local record.
	ec2FixtureRemove(t, filepath.Join(bin, "hide-instances"))
	err := ec2TestMustFail(t, ec2TestDestroy(root, "builder", true))
	if !strings.Contains(err.Error(), "still lists instance") {
		t.Fatalf("%v", err)
	}
	if len(ec2TestRecords(t, root)) == 0 {
		t.Fatal("the record was forgotten")
	}
	if !ec2FixtureExists(filepath.Join(bin, "group.json")) || !ec2FixtureExists(filepath.Join(bin, "key.json")) {
		t.Fatal("the cloud resources were deleted")
	}
	ec2TestExpectInstanceState(t, bin, "running")

	// A normal destroy still terminates the instance and cleans up.
	check(t, ec2TestDestroy(root, "builder", false))
	if len(ec2TestRecords(t, root)) != 0 {
		t.Fatal("the record remains")
	}
	ec2TestExpectInstanceState(t, bin, "terminated")
}

func TestRecordsWrittenBeforeAbsentInstanceRetentionFinishCleanup(t *testing.T) {
	if ec2FixtureChild(t, "") {
		return
	}
	fixture := ec2FixtureDirectory(t)
	bin := filepath.Join(fixture, "bin")
	root := core.Ec2RecordsDir()
	check(t, ec2Create(ec2TestCreateArgs(), root))
	// Records from before the retention check have no launch window to
	// protect. The instance was terminated, and EC2 has forgotten it.
	record := ec2TestLatest(t, root)
	directory, err := record.Directory(root)
	check(t, err)
	path := filepath.Join(directory, "resources.json")
	stored, ok := ec2FixtureJSON(t, path).(jsonvalue.Object)
	if !ok {
		t.Fatal("the record is not an object")
	}
	stored.Delete("launch_acknowledged")
	ec2FixtureWrite(t, path, string(ec2Marshal(t, stored)))
	instance, ok := ec2FixtureJSON(t, filepath.Join(bin, "instance.json")).(jsonvalue.Object)
	if !ok {
		t.Fatal("the instance is not an object")
	}
	state, _ := valueMember(instance, "State").(jsonvalue.Object)
	state.Set("Name", "terminated")
	instance.Set("State", state)
	ec2FixtureWrite(t, filepath.Join(bin, "instance.json"), string(ec2Marshal(t, instance)))
	ec2FixtureWrite(t, filepath.Join(bin, "hide-instances"), "")

	check(t, ec2TestDestroy(root, "builder", false))
	if len(ec2TestRecords(t, root)) != 0 {
		t.Fatal("the record remains")
	}
	if ec2FixtureExists(filepath.Join(bin, "group.json")) || ec2FixtureExists(filepath.Join(bin, "key.json")) {
		t.Fatal("the cloud resources remain")
	}
}

func TestSpotCapacityRefusalsTryNextZone(t *testing.T) {
	if ec2FixtureChild(t, "") {
		return
	}
	fixture := ec2FixtureDirectory(t)
	bin := filepath.Join(fixture, "bin")
	root := core.Ec2RecordsDir()
	for _, code := range []string{
		"InsufficientInstanceCapacity",
		"CapacityNotAvailable",
		"capacity-not-available",
		"UnfulfillableCapacity",
		"unfulfillable",
	} {
		ec2FixtureWrite(t, filepath.Join(bin, "errors.json"), string(ec2Marshal(t, []any{
			ec2Object("operation", "run-instances", "zone", "us-east-1a", "code", code, "message", "capacity unavailable"),
		})))
		args := ec2TestCreateArgs()
		args.spot = true
		args.zone = append(args.zone, "us-east-1b")
		check(t, ec2Create(args, root))
		record := ec2TestLatest(t, root)
		if len(record.Attempts) != 2 {
			t.Fatalf("%s: %d attempts", code, len(record.Attempts))
		}
		if zone := record.Attempts[1].Zone; zone == nil || *zone != "us-east-1b" {
			t.Fatalf("%s: second zone %v", code, zone)
		}
		check(t, ec2TestDestroy(root, "builder", false))
		ec2FixtureRemove(t, filepath.Join(bin, "instance.json"))
	}
	// AWS leaves a SpotMaxPriceTooLow request open, so it may still launch:
	// the search stops and keeps the uncertain record instead of advancing.
	ec2FixtureWrite(t, filepath.Join(bin, "errors.json"), string(ec2Marshal(t, []any{
		ec2Object("operation", "run-instances", "zone", "us-east-1a", "code", "SpotMaxPriceTooLow", "message", "max price below the Spot price"),
	})))
	args := ec2TestCreateArgs()
	args.spot = true
	args.zone = append(args.zone, "us-east-1b")
	err := ec2TestMustFail(t, ec2Create(args, root))
	if !strings.Contains(err.Error(), "retained for inspection") {
		t.Fatalf("%v", err)
	}
	record := ec2TestLatest(t, root)
	if len(record.Attempts) != 1 {
		t.Fatalf("%d attempts", len(record.Attempts))
	}
	if !record.LaunchUncertain {
		t.Fatal("the launch is not uncertain")
	}
}

func TestSpotQuotaRefusalsSkipZonesButTryNextType(t *testing.T) {
	if ec2FixtureChild(t, "") {
		return
	}
	fixture := ec2FixtureDirectory(t)
	bin := filepath.Join(fixture, "bin")
	root := core.Ec2RecordsDir()
	for _, code := range []string{
		"MaxSpotInstanceCountExceeded",
		"VcpuLimitExceeded",
		"InstanceLimitExceeded",
	} {
		ec2FixtureWrite(t, filepath.Join(bin, "errors.json"), string(ec2Marshal(t, []any{
			ec2Object("operation", "run-instances", "instance_type", "c8id.16xlarge", "code", code, "message", "quota exceeded"),
		})))
		args := ec2TestCreateArgs()
		args.spot = true
		args.zone = append(args.zone, "us-east-1b")
		args.instanceType = append(args.instanceType, "m8id.8xlarge")
		check(t, ec2Create(args, root))
		record := ec2TestLatest(t, root)
		if len(record.Attempts) != 2 {
			t.Fatalf("%s: %d attempts", code, len(record.Attempts))
		}
		if kind := record.Attempts[1].InstanceType; kind == nil || *kind != "m8id.8xlarge" {
			t.Fatalf("%s: second type %v", code, kind)
		}
		if zone := record.Attempts[1].Zone; zone == nil || *zone != "us-east-1a" {
			t.Fatalf("%s: second zone %v", code, zone)
		}
		check(t, ec2TestDestroy(root, "builder", false))
		ec2FixtureRemove(t, filepath.Join(bin, "instance.json"))
	}
}

func TestEc2CreateRequiresPositiveContainerDefaults(t *testing.T) {
	for _, test := range []struct {
		sizes []string
		kind  ErrorKind
	}{
		{[]string{"--memory-gib", "32"}, ErrorKindMissingRequiredArgument},
		{[]string{"--cpus", "16"}, ErrorKindMissingRequiredArgument},
		{[]string{"--cpus", "0", "--memory-gib", "32"}, ErrorKindValueValidation},
		{[]string{"--cpus", "16", "--memory-gib", "0"}, ErrorKindValueValidation},
	} {
		arguments := append([]string{"ec2", "create", "c8id.16xlarge", "--zone", "us-east-1a"}, test.sizes...)
		_, err := parseCommandLine(arguments)
		var usage *UsageError
		if !errors.As(err, &usage) {
			t.Fatalf("%q: expected a usage error, got %v", arguments, err)
		}
		if usage.Kind != test.kind {
			t.Fatalf("%q: %s, want %s: %s", arguments, usage.Kind, test.kind, usage.Message)
		}
	}
}

func TestTuneAppliesTheKernelLimitsToAnExistingHost(t *testing.T) {
	if output := ec2FixtureOutput(t, ""); output != nil {
		if !output.Status.Success() {
			t.Fatalf("%s", output.Stderr)
		}
		return
	}
	fixture := ec2FixtureDirectory(t)
	if _, _, err := core.ConfigUpdate(func(config *core.Config) (struct{}, error) {
		machineID, err := core.NewMachineID("builder")
		if err != nil {
			return struct{}{}, err
		}
		user := "ubuntu"
		if config.Machines == nil {
			config.Machines = map[core.MachineID]core.Machine{}
		}
		config.Machines[machineID] = core.MachineSsh{
			SSH:             core.SshConnection{Host: "192.0.2.7", User: &user},
			WorkspacePrefix: core.DefaultWorkspacePrefix,
		}
		return struct{}{}, nil
	}); err != nil {
		t.Fatal(err)
	}
	check(t, ec2Tune(ec2CommandTune{host: "builder"}))
	script, err := os.ReadFile(filepath.Join(fixture, "tune-script"))
	check(t, err)
	for _, sysctl := range []string{
		"fs.inotify.max_user_instances = 8192",
		"fs.inotify.max_user_watches = 1048576",
		"user.max_inotify_instances = 8192",
		"kernel.keys.maxkeys = 4096",
		"kernel.keys.maxbytes = 409600",
	} {
		if !strings.Contains(string(script), sysctl) {
			t.Fatalf("the script lacks %s", sysctl)
		}
	}
	if !strings.Contains(string(script), "sysctl --system") {
		t.Fatal("the script does not reload the limits")
	}
	callsBody, err := os.ReadFile(filepath.Join(fixture, "ssh-calls"))
	check(t, err)
	calls := string(callsBody)
	if !strings.Contains(calls, "sudo bash -s") {
		t.Fatal(calls)
	}
	if !strings.Contains(calls, "cat /proc/sys/fs/inotify/max_user_instances") {
		t.Fatal(calls)
	}
	err = ec2TestMustFail(t, ec2Tune(ec2CommandTune{host: "missing"}))
	if !strings.Contains(err.Error(), "no ssh machine named") {
		t.Fatalf("%v", err)
	}
}

func TestCapacityPreferencesCleanRefusalsSkipRegionsAndPreserveInventoryHistory(t *testing.T) {
	if output := ec2FixtureOutput(t, ""); output != nil {
		stdout := string(output.Stdout)
		start := strings.Index(stdout, "{")
		if start < 0 {
			t.Fatal("JSON create result")
		}
		var raw json.RawMessage
		check(t, json.NewDecoder(strings.NewReader(stdout[start:])).Decode(&raw))
		parsed, err := jsonvalue.Parse(raw)
		check(t, err)
		if got := valueMember(parsed, "region"); !valueIs(got, "us-west-2") {
			t.Fatalf("region %v", got)
		}
		if got := valueMember(parsed, "zone"); !valueIs(got, "us-west-2b") {
			t.Fatalf("zone %v", got)
		}
		if got := valueMember(parsed, "instance_type"); !valueIs(got, "m8id.8xlarge") {
			t.Fatalf("instance type %v", got)
		}
		if got := valueMember(parsed, "zfs_cache"); got != false {
			t.Fatalf("zfs cache %v", got)
		}
		if attempts, _ := valueArray(valueMember(parsed, "attempts")); len(attempts) != 10 {
			t.Fatalf("%d attempts", len(attempts))
		}
		if !strings.Contains(stdout, "VcpuLimitExceeded") || !strings.Contains(stdout, "OptInRequired") {
			t.Fatalf("the output lacks the refusals:\n%s", stdout)
		}
		return
	}
	fixture := ec2FixtureDirectory(t)
	bin := filepath.Join(fixture, "bin")
	root := core.Ec2RecordsDir()
	ec2FixtureWrite(t, filepath.Join(bin, "multi-region"), "")
	// Hard-won: #1523: a deleted default subnet stopped the region-only search.
	ec2FixtureWrite(t, filepath.Join(bin, "missing-subnets.json"), `["us-west-1a","us-west-1b"]`)
	ec2FixtureWrite(t, filepath.Join(bin, "errors.json"), string(ec2Marshal(t, []any{
		ec2Object("operation", "run-instances", "region", "us-east-1", "code", "VcpuLimitExceeded", "message", "On-Demand Standard vCPU quota exceeded"),
		ec2Object("operation", "describe-instances", "region", "us-east-2", "code", "OptInRequired", "message", "Region is not opted in"),
		ec2Object("operation", "run-instances", "region", "us-west-2", "instance_type", "c8id.16xlarge", "zone", "us-west-2a", "code", "InsufficientInstanceCapacity", "message", "No capacity; suggested zones are hints"),
		ec2Object("operation", "run-instances", "region", "us-west-2", "instance_type", "c8id.16xlarge", "zone", "us-west-2b", "code", "Unsupported", "message", "The requested instance type is not supported in this availability zone"),
	})))
	ec2FixtureWrite(t, filepath.Join(bin, "unoffered.json"), `[["us-west-2","m8id.8xlarge","us-west-2a"]]`)
	args := ec2TestParsedCreate(t,
		"--instance", "ec2-fixture", "ec2", "create",
		"--cpus", "16", "--memory-gib", "32",
		"--type", "c8id.16xlarge,m8id.8xlarge",
		"--zone", "us-east-1b", "--zone", "us-east-1a",
		"--region", "us-east-1,us-east-2,us-west-1", "--region", "us-west-2",
		"--name", "builder", "--ssh-cidr", "192.0.2.3/32", "--json")
	check(t, ec2Create(args, root))
	record := ec2TestLatest(t, root)
	if record.Region != "us-west-2" {
		t.Fatalf("region %s", record.Region)
	}
	if len(record.Attempts) != 10 {
		t.Fatalf("%d attempts", len(record.Attempts))
	}
	if record.Attempts[0].Outcome != "skipped_region" || record.Attempts[1].Outcome != "skipped_region" {
		t.Fatalf("outcomes %s %s", record.Attempts[0].Outcome, record.Attempts[1].Outcome)
	}
	if last := record.Attempts[len(record.Attempts)-1]; last.Outcome != "created" {
		t.Fatalf("last outcome %s", last.Outcome)
	}
	calls := ec2FixtureCalls(t, bin)
	invariantKeys := map[string]struct{}{}
	for _, call := range calls {
		operation, _ := valueString(valueMember(call, "operation"))
		if !slices.Contains([]string{"get-caller-identity", "describe-instance-types", "get-parameter", "describe-images"}, operation) {
			continue
		}
		arguments, _ := valueArray(valueMember(call, "args"))
		region := "None"
		for index := 0; index+1 < len(arguments); index++ {
			if valueIs(arguments[index], "--region") {
				found, _ := valueString(arguments[index+1])
				region = "Some(" + found + ")"
				break
			}
		}
		key := region + ":" + operation + ":" + string(ec2Marshal(t, valueMember(call, "request")))
		if _, repeated := invariantKeys[key]; repeated {
			t.Fatalf("invariant lookup repeated across AZ retries: %s", key)
		}
		invariantKeys[key] = struct{}{}
	}
	launches := ec2TestCallsOf(calls, "run-instances")
	for _, attempt := range record.Attempts[2:6] {
		if attempt.Reason == nil || !strings.Contains(*attempt.Reason, "no default subnet") {
			t.Fatalf("attempt %+v", attempt)
		}
	}
	for _, call := range calls {
		if !valueIs(valueMember(call, "operation"), "import-key-pair") {
			continue
		}
		arguments, _ := valueArray(valueMember(call, "args"))
		if slices.ContainsFunc(arguments, func(argument any) bool { return valueIs(argument, "us-west-1") }) {
			t.Fatal("a key pair was imported in a region without a default subnet")
		}
	}
	var placements [][2]string
	for _, launch := range launches {
		kind, _ := valueString(ec2TestPath(launch, "request", "InstanceType"))
		zone, _ := valueString(ec2TestPath(launch, "request", "Placement", "AvailabilityZone"))
		placements = append(placements, [2]string{kind, zone})
	}
	expected := [][2]string{
		{"c8id.16xlarge", "us-east-1b"},
		{"c8id.16xlarge", "us-west-2a"},
		{"c8id.16xlarge", "us-west-2b"},
		{"m8id.8xlarge", "us-west-2b"},
	}
	if !slices.Equal(placements, expected) {
		t.Fatalf("placements %v, want %v", placements, expected)
	}
	tokens := map[string]struct{}{}
	for _, launch := range launches {
		token, _ := valueString(ec2TestPath(launch, "request", "ClientToken"))
		tokens[token] = struct{}{}
	}
	if len(tokens) != len(launches) {
		t.Fatal("different requests must never reuse AWS client tokens")
	}
	rows, complete := ec2TestInventory(t, root)
	if !complete {
		t.Fatal("an explicitly disabled region does not hide usable inventory")
	}
	if !slices.ContainsFunc(rows, func(row jsonvalue.Object) bool {
		_, isString := valueString(valueMember(row, "error"))
		return valueIs(valueMember(row, "region"), "us-east-2") && isString
	}) {
		t.Fatal("the region that is not opted in is not reported")
	}
	winnerIndex := slices.IndexFunc(rows, func(row jsonvalue.Object) bool {
		return valueIs(valueMember(row, "instance_id"), "i-test")
	})
	if winnerIndex < 0 {
		t.Fatal("the created host is not in the inventory")
	}
	winner := rows[winnerIndex]
	if !valueIs(valueMember(winner, "region"), "us-west-2") {
		t.Fatalf("winner region %v", valueMember(winner, "region"))
	}
	if attempts, _ := valueArray(valueMember(winner, "attempts")); len(attempts) != 10 {
		t.Fatalf("%d attempts", len(attempts))
	}
	check(t, ec2List(ec2CommandList{json: false}, root))
	// Snapshot copies cached on the host die with it; another host's stay.
	latest := ec2TestLatest(t, root)
	directory, err := latest.Directory(root)
	check(t, err)
	key := filepath.Join(directory, "id_ed25519")
	for _, entry := range []struct {
		session, identity string
		machineID         core.MachineID
	}{
		{"destroyed-host", key, "builder"},
		{"other-host", "/elsewhere/id_ed25519", "other"},
	} {
		identity := entry.identity
		encoded, err := core.SerdeJSON(core.SshTarget{
			Destination: "ubuntu@192.0.2.9",
			SSHArgs:     core.SSHArgsWithIdentity(nil, &identity),
		})
		check(t, err)
		host := "ssh:" + string(encoded)
		if _, err := store.RecordHostSnapshotCacheEntry(entry.session, host, "sha", "/cache/archive.hel.zip", time.Now().UTC().Format(time.RFC3339Nano), &entry.machineID); err != nil {
			t.Fatal(err)
		}
	}
	check(t, ec2TestDestroy(root, "builder", false))
	entries, err := store.ListAllHostSnapshotCacheEntries()
	check(t, err)
	var cached []string
	for _, entry := range entries {
		cached = append(cached, entry.SessionID)
	}
	if !slices.Equal(cached, []string{"other-host"}) {
		t.Fatalf("cached copies %v", cached)
	}
	for _, region := range []string{"us-east-1", "us-east-2", "us-west-1", "us-west-2"} {
		if ec2FixtureExists(filepath.Join(bin, region, "key.json")) || ec2FixtureExists(filepath.Join(bin, region, "group.json")) {
			t.Fatalf("%s kept its resources", region)
		}
	}
}

// Hard-won: #1523: destroy kept a superseded candidate record across its lock wait.
func TestDestroyResolvesAReplacedTargetRecordAfterTakingOwnership(t *testing.T) {
	if ec2FixtureChild(t, "") {
		return
	}
	fixture := ec2FixtureDirectory(t)
	bin := filepath.Join(fixture, "bin")
	root := core.Ec2RecordsDir()
	ec2FixtureWrite(t, filepath.Join(bin, "fail-launch"), "")
	_ = ec2TestMustFail(t, ec2Create(ec2TestCreateArgs(), root))
	superseded := ec2TestLatest(t, root)
	args := ec2CommandDestroy{host: "builder"}
	location, err := ec2LocateHost(args, root)
	check(t, err)
	oldOperation := ec2CommandDestroy{host: superseded.Operation}
	oldLocation, err := ec2LocateHost(oldOperation, root)
	check(t, err)
	// Drive the exact stale ordering: discovery, replacement under the
	// create lock, then destroy's ownership and current-record selection.
	ec2FixtureRemove(t, filepath.Join(bin, "fail-launch"))
	check(t, ec2Create(ec2TestCreateArgs(), root))
	supersededDirectory, err := superseded.Directory(root)
	check(t, err)
	if ec2FixtureExists(supersededDirectory) {
		t.Fatal("the superseded record's directory remains")
	}
	current := ec2TestLatest(t, root)
	if current.Operation == superseded.Operation {
		t.Fatal("the record was not replaced")
	}
	err = ec2TestMustFail(t, ec2DestroyLocated(oldOperation, root, oldLocation))
	if !strings.Contains(err.Error(), "no longer exists") {
		t.Fatalf("%v", err)
	}
	if _, found := ec2TestConfig(t).Targets["builder"]; !found {
		t.Fatal("the target was removed")
	}
	check(t, ec2DestroyLocated(args, root, location))
	if len(ec2TestRecords(t, root)) != 0 {
		t.Fatal("the record remains")
	}
	if _, found := ec2TestConfig(t).Targets["builder"]; found {
		t.Fatal("the target remains")
	}
	ec2TestExpectInstanceState(t, bin, "terminated")
	currentDirectory, err := current.Directory(root)
	check(t, err)
	if ec2FixtureExists(currentDirectory) {
		t.Fatal("the current record's directory remains")
	}
	if ec2FixtureExists(filepath.Join(bin, "key.json")) || ec2FixtureExists(filepath.Join(bin, "group.json")) {
		t.Fatal("the cloud resources remain")
	}
}

func TestCleanupFailureStopsCapacityFallbackAndRetainsRecoveryKeys(t *testing.T) {
	if ec2FixtureChild(t, "") {
		return
	}
	fixture := ec2FixtureDirectory(t)
	bin := filepath.Join(fixture, "bin")
	root := core.Ec2RecordsDir()
	ec2FixtureWrite(t, filepath.Join(bin, "errors.json"), string(ec2Marshal(t, []any{
		ec2Object("operation", "run-instances", "code", "InsufficientInstanceCapacity", "message", "No capacity"),
		ec2Object("operation", "delete-security-group", "code", "UnauthorizedOperation", "message", "Cleanup refused"),
	})))
	args := ec2TestCreateArgs()
	args.zone = append(args.zone, "us-east-1b")
	err := ec2TestMustFail(t, ec2Create(args, root))
	if !strings.Contains(err.Error(), "refusal cleanup failed") {
		t.Fatalf("%v", err)
	}
	record := ec2TestLatest(t, root)
	if record.State != ec2RecordStateActive {
		t.Fatalf("state %s", record.State)
	}
	if !strings.Contains(err.Error(), record.Operation) {
		t.Fatalf("the error does not name the operation: %v", err)
	}
	directory, err2 := record.Directory(root)
	check(t, err2)
	if !ec2FixtureExists(filepath.Join(directory, "id_ed25519")) {
		t.Fatal("the recovery key is gone")
	}
	if !ec2FixtureExists(filepath.Join(bin, "key.json")) || !ec2FixtureExists(filepath.Join(bin, "group.json")) {
		t.Fatal("the cloud resources were deleted")
	}
	if launches := ec2TestCallsOf(ec2FixtureCalls(t, bin), "run-instances"); len(launches) != 1 {
		t.Fatalf("%d launches", len(launches))
	}
	ec2FixtureRemove(t, filepath.Join(bin, "errors.json"))
	check(t, ec2TestDestroy(root, record.Operation, false))
	if len(ec2TestRecords(t, root)) != 0 {
		t.Fatal("the record remains")
	}
}

func TestUncertainLaunchAndErrorsAfterAcceptanceNeverLaunchAnotherCandidate(t *testing.T) {
	if ec2FixtureChild(t, "") {
		return
	}
	fixture := ec2FixtureDirectory(t)
	bin := filepath.Join(fixture, "bin")
	root := core.Ec2RecordsDir()
	for _, uncertain := range []bool{true, false} {
		if uncertain {
			ec2FixtureWrite(t, filepath.Join(bin, "lost-launch-response"), "")
		} else {
			ec2FixtureWrite(t, filepath.Join(bin, "errors.json"), `[{"operation":"wait instance-running","code":"InsufficientInstanceCapacity","message":"An error after the launch was accepted"}]`)
		}
		args := ec2TestCreateArgs()
		args.zone = append(args.zone, "us-east-1b")
		err := ec2TestMustFail(t, ec2Create(args, root))
		if !strings.Contains(err.Error(), "retained for inspection") {
			t.Fatalf("%v", err)
		}
		record := ec2TestLatest(t, root)
		if (record.InstanceID == nil) != uncertain {
			t.Fatalf("uncertain %v, instance %v", uncertain, record.InstanceID)
		}
		directory, err := record.Directory(root)
		check(t, err)
		if !ec2FixtureExists(filepath.Join(directory, "id_ed25519")) {
			t.Fatal("the recovery key is gone")
		}
		launches := ec2TestCallsOf(ec2FixtureCalls(t, bin), "run-instances")
		var candidates []string
		for _, launch := range launches {
			token, _ := valueString(ec2TestPath(launch, "request", "ClientToken"))
			if !slices.Contains(candidates, token) {
				candidates = append(candidates, token)
			}
		}
		want := 2
		if uncertain {
			want = 1
		}
		if len(candidates) != want {
			t.Fatalf("uncertain %v: launch candidates %v, want %d", uncertain, candidates, want)
		}
		if uncertain {
			ec2FixtureRemove(t, filepath.Join(bin, "lost-launch-response"))
		} else {
			ec2FixtureRemove(t, filepath.Join(bin, "errors.json"))
		}
		check(t, ec2TestDestroy(root, record.Operation, false))
		if len(ec2TestRecords(t, root)) != 0 {
			t.Fatal("the record remains")
		}
	}
}

func TestAWSContractPreservesConfigurationAndKeysUntilTerminationSucceeds(t *testing.T) {
	if ec2FixtureChild(t, "") {
		return
	}
	fixture := ec2FixtureDirectory(t)
	bin := filepath.Join(fixture, "bin")
	root := core.Ec2RecordsDir()
	ec2FixtureWrite(t, filepath.Join(bin, "ebs-settings"), `{"VolumeSize":512,"Throughput":500,"Iops":12000}`)
	args := ec2TestParsedCreate(t,
		"--instance", "ec2-fixture", "ec2", "create", "c8id.16xlarge",
		"--cpus", "16", "--memory-gib", "32",
		"--zone", "us-east-1a", "--name", "builder", "--ssh-cidr", "192.0.2.3/32",
		"--disk-gib", "512", "--disk-mbps", "500", "--disk-iops", "12000", "--json")
	check(t, ec2Create(args, root))
	if !ec2FixtureExists(filepath.Join(bin, "image-ready")) {
		t.Fatal("the image was not downloaded")
	}
	pulledBody, err := os.ReadFile(filepath.Join(bin, "image-pull-args"))
	check(t, err)
	var pulled []string
	check(t, json.Unmarshal(pulledBody, &pulled))
	if !slices.Equal(pulled, []string{"pull", "--platform=linux/amd64", core.DefaultSessionImage}) {
		t.Fatalf("pulled %v", pulled)
	}

	launch := ec2TestFirstCall(t, ec2FixtureCalls(t, bin), "run-instances")
	if _, found := ec2TestPath(launch, "request").(jsonvalue.Object).Get("InstanceMarketOptions"); found {
		t.Fatal("an on-demand launch named market options")
	}
	specifications, _ := valueArray(ec2TestPath(launch, "request", "TagSpecifications"))
	if slices.ContainsFunc(specifications, func(specification any) bool {
		return valueIs(valueMember(specification, "ResourceType"), "spot-instances-request")
	}) {
		t.Fatal("an on-demand launch tagged a spot request")
	}
	record := ec2TestLatest(t, root)
	encoded, err := core.SerdeJSON(record)
	check(t, err)
	parsedRecord, err := jsonvalue.Parse(encoded)
	check(t, err)
	legacy := parsedRecord.(jsonvalue.Object)
	if _, found := legacy.Get("spot"); found {
		t.Fatal("an on-demand record names spot")
	}
	legacy.Delete("state")
	legacy.Delete("attempts")
	directory, err := record.Directory(root)
	check(t, err)
	ec2FixtureWrite(t, filepath.Join(directory, "resources.json"), string(ec2Marshal(t, legacy)))
	// Hard-won: #1481: a terminated VM with the same target blocked teardown.
	ec2FixtureWrite(t, filepath.Join(bin, "historical"), "")
	before := ec2TestConfig(t)
	machine := ec2TestSSHMachine(t, before, "builder")
	if machine.SSH.Host != "192.0.2.7" {
		t.Fatalf("host %s", machine.SSH.Host)
	}
	if machine.TargetBuildCache == nil || machine.TargetBuildCache.Directory == nil || *machine.TargetBuildCache.Directory != "/mnt/ebs/mbx" {
		t.Fatalf("build cache %+v", machine.TargetBuildCache)
	}
	if info, err := os.Stat(filepath.Join(fixture, "remote-home", ".local/bin/mbx")); err != nil || !info.Mode().IsRegular() {
		t.Fatalf("mbx was not installed: %v", err)
	}
	podman, isPodman := before.Targets["builder"].(core.TargetTemplateSshPodman)
	if !isPodman || podman.ContainerTemplate.CPUs == nil || *podman.ContainerTemplate.CPUs != "16" ||
		podman.ContainerTemplate.Memory == nil || *podman.ContainerTemplate.Memory != "32g" {
		t.Fatalf("target %#v", before.Targets["builder"])
	}
	// A concurrent, unrelated editor change must survive destruction.
	if _, _, err := core.ConfigUpdate(func(config *core.Config) (struct{}, error) {
		machineID, err := core.NewMachineID("other")
		if err != nil {
			return struct{}{}, err
		}
		if config.Machines == nil {
			config.Machines = map[core.MachineID]core.Machine{}
		}
		config.Machines[machineID] = core.MachineSsh{
			SSH:             core.SshConnection{Host: "other.example"},
			WorkspacePrefix: "workspaces",
		}
		return struct{}{}, nil
	}); err != nil {
		t.Fatal(err)
	}
	ec2FixtureWrite(t, filepath.Join(bin, "account"), "999999999999")
	wrongAccount := ec2TestMustFail(t, ec2TestDestroy(root, "builder", false))
	if !strings.Contains(wrongAccount.Error(), "differs from the host's account") {
		t.Fatalf("%v", wrongAccount)
	}
	if ec2TestLatest(t, root).DestroyRequested {
		t.Fatal("account mismatch disarmed replacement")
	}
	if !ec2FixtureExists(filepath.Join(directory, "id_ed25519")) {
		t.Fatal("the key is gone")
	}
	ec2FixtureRemove(t, filepath.Join(bin, "account"))
	ec2FixtureWrite(t, filepath.Join(bin, "fail-terminate"), "")
	if err := ec2TestMustFail(t, ec2TestDestroy(root, "builder", false)); !strings.Contains(err.Error(), "TerminateInstances") {
		t.Fatalf("%v", err)
	}
	if !ec2TestLatest(t, root).DestroyRequested {
		t.Fatal("failed teardown did not retain the destroy request")
	}
	if _, found := ec2TestConfig(t).Targets["builder"]; !found {
		t.Fatal("the target was removed before termination")
	}
	if !ec2FixtureExists(filepath.Join(directory, "id_ed25519")) {
		t.Fatal("the key is gone")
	}
	for _, name := range []string{"key.json", "group.json", "address.json"} {
		if !ec2FixtureExists(filepath.Join(bin, name)) {
			t.Fatalf("%s was deleted before termination", name)
		}
	}
	ec2FixtureRemove(t, filepath.Join(bin, "fail-terminate"))
	check(t, ec2TestDestroy(root, "builder", false))
	after := ec2TestConfig(t)
	if _, found := after.Machines["builder"]; found {
		t.Fatal("the machine remains")
	}
	if _, found := after.Targets["builder"]; found {
		t.Fatal("the target remains")
	}
	if _, found := after.Machines["other"]; !found {
		t.Fatal("an unrelated machine was removed")
	}
	if ec2FixtureExists(directory) {
		t.Fatal("the record's directory remains")
	}
	for _, name := range []string{"key.json", "group.json", "address.json"} {
		if ec2FixtureExists(filepath.Join(bin, name)) {
			t.Fatalf("%s remains", name)
		}
	}
	calls := ec2FixtureCalls(t, bin)
	terminated := -1
	for index := len(calls) - 1; index >= 0; index-- {
		if valueIs(valueMember(calls[index], "operation"), "describe-instances") && valueMember(valueMember(calls[index], "request"), "InstanceIds") != nil {
			terminated = index
			break
		}
	}
	removed := slices.IndexFunc(calls, func(call jsonvalue.Object) bool {
		return valueIs(valueMember(call, "operation"), "delete-security-group")
	})
	if terminated < 0 || removed < 0 || terminated >= removed {
		t.Fatalf("termination at %d, group deletion at %d", terminated, removed)
	}
}

func TestNitroCreateUsesEnclaveAmiAndVerifiedBootstrapBeforeRegistration(t *testing.T) {
	if ec2FixtureChild(t, "") {
		return
	}
	fixture := ec2FixtureDirectory(t)
	ec2FixtureWrite(t, filepath.Join(fixture, "parallel-pulls"), "")
	bin := filepath.Join(fixture, "bin")
	root := core.Ec2RecordsDir()
	ec2FixtureWrite(t, filepath.Join(bin, "nitro"), "")
	bundleImage := "ghcr.io/example/project:built"
	if _, _, err := core.ConfigUpdate(func(config *core.Config) (struct{}, error) {
		if config.Bundles == nil {
			config.Bundles = map[string]core.ProjectBundle{}
		}
		config.Bundles["app"] = core.ProjectBundle{
			PrimaryRepo: "app",
			Repositories: []core.ProjectRepository{{
				ID:          "app",
				Github:      pointer("example/app"),
				Destination: "app",
			}},
		}
		if config.Images.Bundles == nil {
			config.Images.Bundles = map[string]map[string]string{}
		}
		config.Images.Bundles["app"] = map[string]string{"linux/amd64": bundleImage}
		return struct{}{}, nil
	}); err != nil {
		t.Fatal(err)
	}
	worker := filepath.Join(fixture, "remote-home", core.MicrovmEngineWorker)
	check(t, os.MkdirAll(filepath.Dir(worker), 0o777))
	dispatcher, err := os.ReadFile(core.FakeWorkerDispatcher())
	check(t, err)
	ec2WriteExecutable(t, worker, string(dispatcher))
	args := ec2TestParsedCreate(t,
		"--instance", "ec2-fixture", "ec2", "create", "c8id.16xlarge",
		"--cpus", "16", "--memory-gib", "32", "--runtime", "nitro",
		"--zone", "us-east-1a", "--ssh-cidr", "192.0.2.3/32", "--name", "builder",
		"--mbx-remote", "s3://fixture-cache/nitro/mbx", "--mbx-remote-region", "us-west-2")
	check(t, ec2Create(args, root))

	calls := ec2FixtureCalls(t, bin)
	var iamCalls []jsonvalue.Object
	for _, call := range calls {
		arguments, _ := valueArray(valueMember(call, "args"))
		if slices.ContainsFunc(arguments, func(argument any) bool { return valueIs(argument, "iam") }) {
			iamCalls = append(iamCalls, call)
		}
	}
	var iamOperations []string
	for _, call := range iamCalls {
		operation, _ := valueString(valueMember(call, "operation"))
		iamOperations = append(iamOperations, operation)
	}
	wantOperations := []string{
		"get-role", "create-role", "put-role-policy", "get-instance-profile",
		"create-instance-profile", "add-role-to-instance-profile", "get-instance-profile",
	}
	if !slices.Equal(iamOperations, wantOperations) {
		t.Fatalf("IAM operations %v, want %v", iamOperations, wantOperations)
	}
	name := "mjolnir-nitro-mbx-c32e5a4f"
	if got := ec2TestPath(iamCalls[1], "request", "RoleName"); !valueIs(got, name) {
		t.Fatalf("role name %v", got)
	}
	if got, want := valueMember(iamCalls[5], "request"), any(ec2Object("InstanceProfileName", name, "RoleName", name)); !jsonvalue.Equal(got, want) {
		t.Fatalf("add role request %v", got)
	}
	policyText, _ := valueString(ec2TestPath(iamCalls[2], "request", "PolicyDocument"))
	policy, err := jsonvalue.Parse([]byte(policyText))
	check(t, err)
	statements, ok := valueArray(valueMember(policy, "Statement"))
	if !ok || len(statements) != 2 {
		t.Fatalf("policy statement %v", valueMember(policy, "Statement"))
	}
	for i, expected := range [][2]string{{"s3:GetObject", "arn:aws:s3:::fixture-cache/nitro/mbx/*"}, {"s3:ListBucket", "arn:aws:s3:::fixture-cache"}} {
		if !valueIs(valueMember(statements[i], "Effect"), "Allow") || !valueIs(valueMember(statements[i], "Action"), expected[0]) || !valueIs(valueMember(statements[i], "Resource"), expected[1]) {
			t.Fatalf("policy statement %v", statements[i])
		}
	}
	launches := ec2TestCallsOf(calls, "run-instances")
	if len(launches) != 2 {
		t.Fatalf("%d launches", len(launches))
	}
	if !jsonvalue.Equal(valueMember(launches[0], "request"), valueMember(launches[1], "request")) {
		t.Fatal("the retried launch differs from the first")
	}
	launch := launches[1]
	if got := ec2TestPath(launch, "request", "IamInstanceProfile"); !jsonvalue.Equal(got, ec2Object("Name", name)) {
		t.Fatalf("instance profile %v", got)
	}
	if got := ec2TestPath(launch, "request", "MetadataOptions", "HttpPutResponseHopLimit"); !jsonvalue.Equal(got, int64(1)) {
		t.Fatalf("hop limit %v", got)
	}
	if got := ec2TestPath(launch, "request", "EnclaveOptions", "Enabled"); got != true {
		t.Fatalf("enclave options %v", got)
	}
	userData, _ := valueString(ec2TestPath(launch, "request", "UserData"))
	decoded, err := base64.StdEncoding.DecodeString(userData)
	check(t, err)
	bootstrap := string(decoded)
	if !strings.Contains(bootstrap, "1ac8eec866dd5eea14efecf6323e22b23eea24054545338a5b34bc5bca6623cd") {
		t.Fatal("the bootstrap lacks the Firecracker hash")
	}
	if !strings.Contains(bootstrap, "nitro_enclaves.mempool=95%-1G") {
		t.Fatal("the bootstrap lacks the enclave memory pool")
	}
	if len(ec2TestCallsOf(calls, "describe-images")) != 0 {
		t.Fatal("a Nitro create looked up an Ubuntu image")
	}
	barrier, err := os.ReadDir(filepath.Join(fixture, "remote-home", "pull-barrier"))
	check(t, err)
	done := 0
	for _, entry := range barrier {
		if filepath.Ext(entry.Name()) == ".done" {
			done++
		}
	}
	if done != 2 {
		t.Fatalf("%d image pulls passed the rendezvous, want both to pass it concurrently", done)
	}
	sshCallsBody, err := os.ReadFile(filepath.Join(fixture, "ssh-calls"))
	check(t, err)
	sshCalls := string(sshCallsBody)
	if !strings.Contains(sshCalls, "ec2-user@192.0.2.1") {
		t.Fatal(sshCalls)
	}
	if !strings.Contains(sshCalls, "ec2-user@192.0.2.7") {
		t.Fatal(sshCalls)
	}
	for _, image := range []string{core.DefaultSessionImage, bundleImage} {
		wanted := "'pull' '--platform=linux/amd64' '" + image + "'"
		if !slices.ContainsFunc(strings.Split(sshCalls, "\n"), func(line string) bool {
			return strings.Contains(line, "microvm") && strings.Contains(line, wanted)
		}) {
			t.Fatal(sshCalls)
		}
	}
	record := ec2TestLatest(t, root)
	if record.InstanceID == nil || *record.InstanceID != "i-test" {
		t.Fatalf("instance %v", record.InstanceID)
	}
	config := ec2TestConfig(t)
	cache := config.Machines["builder"].BuildCache()
	if cache == nil {
		t.Fatal("the machine has no build cache")
	}
	if cache.Remote == nil || *cache.Remote != "s3://fixture-cache/nitro/mbx" {
		t.Fatalf("remote %v", cache.Remote)
	}
	if cache.RemoteRegion == nil || *cache.RemoteRegion != "us-west-2" {
		t.Fatalf("remote region %v", cache.RemoteRegion)
	}
	nitro, isNitro := config.Targets["builder"].(core.TargetTemplateSshNitro)
	if !isNitro || nitro.ContainerTemplate.CPUs == nil || *nitro.ContainerTemplate.CPUs != "16" ||
		nitro.ContainerTemplate.Memory == nil || *nitro.ContainerTemplate.Memory != "32g" {
		t.Fatalf("target %#v", config.Targets["builder"])
	}
	if len(ec2TestCallsOf(calls, "allocate-address")) == 0 {
		t.Fatal("no address was allocated")
	}
	if len(ec2TestCallsOf(calls, "associate-address")) == 0 {
		t.Fatal("no address was associated")
	}
}

func TestPodmanPreloadAndWorkerPrestageOverlap(t *testing.T) {
	if ec2FixtureChild(t, "") {
		return
	}
	fixture := ec2FixtureDirectory(t)
	ec2FixtureWrite(t, filepath.Join(fixture, "parallel-podman"), "")
	root := core.Ec2RecordsDir()
	check(t, ec2Create(ec2TestCreateArgs(), root))
	if !ec2FixtureExists(filepath.Join(fixture, "remote-home", "worker-started")) {
		t.Fatal("the worker prestage did not start")
	}
	if !ec2FixtureExists(filepath.Join(fixture, "bin", "image-ready")) {
		t.Fatal("image pull must pass the rendezvous")
	}
	binaries := filepath.Join(fixture, "remote-home", ".local/share/hel/workers/worker-binaries")
	entries, err := os.ReadDir(binaries)
	check(t, err)
	if !slices.ContainsFunc(entries, func(entry os.DirEntry) bool {
		return ec2FixtureExists(filepath.Join(binaries, entry.Name(), "hel"))
	}) {
		t.Fatal("worker prestage must publish successfully after the rendezvous")
	}
	record := ec2TestLatest(t, root)
	check(t, ec2TestDestroy(root, record.Operation, false))
}

func TestMbxUploadFailureRemovesUnpublishedStaging(t *testing.T) {
	if ec2FixtureChild(t, "") {
		return
	}
	fixture := ec2FixtureDirectory(t)
	ec2FixtureWrite(t, filepath.Join(fixture, "fail-mbx-upload"), "")
	root := core.Ec2RecordsDir()
	err := ec2TestMustFail(t, ec2Create(ec2TestCreateArgs(), root))
	if !strings.Contains(err.Error(), "upload the pinned mbx binary") {
		t.Fatalf("%v", err)
	}
	entries, err := os.ReadDir(filepath.Join(fixture, "remote-home", ".local/bin"))
	check(t, err)
	var files []string
	for _, entry := range entries {
		files = append(files, entry.Name())
	}
	if len(files) != 0 {
		t.Fatalf("failed uploads must remove their temporary file: %v", files)
	}
	record := ec2TestLatest(t, root)
	check(t, ec2TestDestroy(root, record.Operation, false))
}

func TestBootstrapFailureWaitsForRunningAndDefersEipUntilCloudInitFinishes(t *testing.T) {
	if ec2FixtureChild(t, "") {
		return
	}
	fixture := ec2FixtureDirectory(t)
	core.InstallScriptOnlyFake(filepath.Join(fixture, "bin"), "cloud-init", "exit 1\n")
	root := core.Ec2RecordsDir()
	err := ec2TestMustFail(t, ec2Create(ec2TestCreateArgs(), root))
	if !strings.Contains(err.Error(), "retained for inspection") {
		t.Fatalf("%v", err)
	}
	if ec2FixtureExists(filepath.Join(fixture, "bin", "address.json")) {
		t.Fatal("EIP must not be associated before cloud-init finishes downloading packages")
	}
	calls := ec2FixtureCalls(t, filepath.Join(fixture, "bin"))
	var operations []string
	for _, call := range calls {
		if operation, ok := valueString(valueMember(call, "operation")); ok {
			operations = append(operations, operation)
		}
	}
	if !slices.ContainsFunc(calls, func(call jsonvalue.Object) bool {
		return valueIs(valueMember(call, "operation"), "describe-instances") && valueMember(valueMember(call, "request"), "InstanceIds") != nil
	}) {
		t.Fatal("the create did not wait for the running state")
	}
	for _, unwanted := range []string{"describe-instance-status", "allocate-address", "associate-address"} {
		if slices.Contains(operations, unwanted) {
			t.Fatalf("the create called %s", unwanted)
		}
	}
	sshCallsBody, err := os.ReadFile(filepath.Join(fixture, "ssh-calls"))
	check(t, err)
	sshCalls := string(sshCallsBody)
	if !strings.Contains(sshCalls, "@192.0.2.1") {
		t.Fatal(sshCalls)
	}
	if !strings.Contains(sshCalls, "IdentitiesOnly=yes") || !strings.Contains(sshCalls, "UserKnownHostsFile=") {
		t.Fatal(sshCalls)
	}
	record := ec2TestLatest(t, root)
	check(t, ec2TestDestroy(root, record.Operation, false))
}

func TestRefusedLaunchIsCleanedAndHistoryDoesNotBlockAnotherCreate(t *testing.T) {
	if ec2FixtureChild(t, "") {
		return
	}
	fixture := ec2FixtureDirectory(t)
	bin := filepath.Join(fixture, "bin")
	root := core.Ec2RecordsDir()
	ec2FixtureWrite(t, filepath.Join(bin, "nvme"), "")
	ec2FixtureWrite(t, filepath.Join(bin, "fail-launch"), "")
	err := ec2TestMustFail(t, ec2Create(ec2TestCreateArgs(), root))
	if !strings.Contains(err.Error(), "all refused attempts were cleaned up") {
		t.Fatalf("%v", err)
	}
	record := ec2TestLatest(t, root)
	if record.State != ec2RecordStateCleanedUp {
		t.Fatalf("state %s", record.State)
	}
	if record.Attempts[0].Reason == nil || !strings.Contains(*record.Attempts[0].Reason, "InsufficientInstanceCapacity") {
		t.Fatalf("reason %v", record.Attempts[0].Reason)
	}
	directory, err := record.Directory(root)
	check(t, err)
	if ec2FixtureExists(filepath.Join(directory, "id_ed25519")) {
		t.Fatal("the refused attempt kept its key")
	}
	if ec2FixtureExists(filepath.Join(bin, "key.json")) || ec2FixtureExists(filepath.Join(bin, "group.json")) {
		t.Fatal("the refused attempt kept its cloud resources")
	}
	// The history survives, but does not force a manual destroy before retry.
	_ = ec2TestMustFail(t, ec2Create(ec2TestCreateArgs(), root))
	if len(ec2TestRecords(t, root)) != 1 {
		t.Fatalf("%d records", len(ec2TestRecords(t, root)))
	}
	record = ec2TestLatest(t, root)
	if _, found := ec2TestConfig(t).Targets["builder"]; found {
		t.Fatal("a refused create registered its target")
	}
	check(t, ec2TestDestroy(root, record.Operation, false))
	if len(ec2TestRecords(t, root)) != 0 {
		t.Fatal("the record remains")
	}
	calls, err := os.ReadFile(filepath.Join(bin, "calls"))
	check(t, err)
	if strings.Contains(string(calls), "terminate-instances") {
		t.Fatal("a refused launch terminated an instance")
	}
	if ec2FixtureExists(filepath.Join(bin, "key.json")) || ec2FixtureExists(filepath.Join(bin, "group.json")) {
		t.Fatal("the cloud resources remain")
	}
}

// Hard-won: 0703826: an optional image-pull failure stranded a ready, billable VM.
func TestSshSetupSelectsExistingServiceUnit(t *testing.T) {
	setup, _, _ := strings.Cut(ec2SSHDScript, "# OpenSSH defaults (MaxSessions")
	// The script runs on the EC2 host; here a POSIX shell stands in for it.
	shell, err := core.POSIXShell()
	check(t, err)
	for _, test := range []struct {
		available string
		succeeds  bool
	}{{"ssh.service", true}, {"sshd.service", true}, {"", false}} {
		directory := t.TempDir()
		ec2WriteExecutable(t, filepath.Join(directory, "systemctl"),
			"#!/bin/sh\nif [ \"$1\" = cat ]; then [ \"$2\" = \"$MJ_SSH_UNIT\" ]; else echo \"$*\" >> \"$MJ_SYSTEMCTL_LOG\"; fi\n")
		command := ec2TestCommand(shell, []string{"-c", setup}, []string{
			"PATH=" + directory,
			"MJ_SSH_UNIT=" + test.available,
			"MJ_SYSTEMCTL_LOG=" + filepath.Join(directory, "calls"),
		})
		output, err := core.RunWithInput(command, nil)
		check(t, err)
		if output.Status.Success() != test.succeeds {
			t.Fatalf("%q: succeeded %v", test.available, output.Status.Success())
		}
		if test.succeeds {
			calls, err := os.ReadFile(filepath.Join(directory, "calls"))
			check(t, err)
			if string(calls) != "start "+test.available+"\n" {
				t.Fatalf("%q: calls %q", test.available, calls)
			}
		} else if !strings.Contains(string(output.Stderr), "Neither ssh.service nor sshd.service exists") {
			t.Fatalf("%q: stderr %q", test.available, output.Stderr)
		}
	}
}

func TestPodmanStorageScriptsGiveUbuntuParentDirectoriesBeforeSubdirectories(t *testing.T) {
	// `install -d -o ubuntu .../.config/x` makes a missing ~/.config root-owned; the
	// user-owned parent must be created first or mbx setup/install cannot write beside it.
	for _, script := range []struct{ name, body string }{
		{"ec2_zfs.sh", ec2ZFSScript},
		{"ec2_ebs_podman.sh", ec2EBSPodmanScript},
	} {
		var lines []string
		for _, line := range rustLines(script.body) {
			lines = append(lines, strings.TrimSpace(line))
		}
		for _, parent := range []string{"/home/ubuntu/.config", "/home/ubuntu/.local"} {
			childPrefix := parent + "/"
			firstChild := slices.IndexFunc(lines, func(line string) bool { return strings.Contains(line, childPrefix) })
			if firstChild < 0 {
				t.Fatalf("%s writes under %s", script.name, parent)
			}
			expected := "install -d -o ubuntu -g ubuntu " + parent
			created := slices.Index(lines, expected)
			if created < 0 {
				t.Fatalf("%s creates %s owned by ubuntu", script.name, parent)
			}
			if created >= firstChild {
				t.Fatalf("%s: %s must be created before %q", script.name, parent, lines[firstChild])
			}
		}
	}
}

// Runs the host's setup script with the local Bash. The script uses
// `mapfile`, which the Bash 3.2 that macOS ships does not have.
func TestEbsSetupSelectsNonRootEbsAcrossNvmeReorderingAndGuardsSignatures(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("the Rust test is #[cfg(target_os = \"linux\")]")
	}
	root := t.TempDir()
	bin := filepath.Join(root, "bin")
	dev := filepath.Join(root, "dev")
	byID := filepath.Join(dev, "disk/by-id")
	fstab := filepath.Join(root, "fstab")
	check(t, os.MkdirAll(bin, 0o777))
	check(t, os.MkdirAll(byID, 0o777))
	check(t, os.WriteFile(fstab, []byte("# /tmp and /mnt/ebs comments must not suppress entries\nLABEL=cloudimg-rootfs / ext4 defaults 0 1\n"), 0o666))
	// Out-of-order Nitro enumeration: nvme0n1 is the secondary EBS disk,
	// nvme1n1 backs /, and nvme2n1 is a local NVMe instance-store SSD.
	for _, disk := range []string{"nvme0n1", "nvme0n1p1", "nvme1n1", "nvme2n1"} {
		check(t, os.WriteFile(filepath.Join(dev, disk), nil, 0o666))
	}
	for _, link := range []struct{ disk, alias string }{
		{"nvme0n1", "nvme-Amazon_Elastic_Block_Store_vol01"},
		{"nvme0n1", "nvme-Amazon_Elastic_Block_Store_vol01_1"},
		{"nvme0n1p1", "nvme-Amazon_Elastic_Block_Store_vol01-part1"},
		{"nvme1n1", "nvme-Amazon_Elastic_Block_Store_vol02"},
		{"nvme2n1", "nvme-Amazon_EC2_NVMe_Instance_Storage_AWS01"},
	} {
		check(t, os.Symlink(filepath.Join(dev, link.disk), filepath.Join(byID, link.alias)))
	}
	for _, tool := range []struct{ name, body string }{
		{"udevadm", "#!/bin/sh\nexit 0\n"},
		{"findmnt", "#!/bin/sh\nprintf '%s/nvme1n1p1\\n' \"$MJ_TEST_DEV\"\n"},
		{"lsblk", "#!/bin/sh\nprintf 'nvme1n1\\n'\n"},
		{"zpool", `#!/bin/sh
set -eu
case "$1" in
    list) test -f "$MJ_TEST_STATE/imported" ;;
    create)
        printf '%s\n' "$*" >> "$MJ_TEST_STATE/create-calls"
        touch "$MJ_TEST_STATE/imported"
        ;;
    import)
        test -f "$MJ_TEST_STATE/exported"
        printf '%s\n' "$*" > "$MJ_TEST_STATE/import-call"
        touch "$MJ_TEST_STATE/imported"
        ;;
    *) exit 2 ;;
esac
`},
		{"wipefs", "#!/bin/sh\ncat \"$MJ_TEST_STATE/signatures\" 2>/dev/null || true\n"},
	} {
		ec2WriteExecutable(t, filepath.Join(bin, tool.name), tool.body)
	}
	state := filepath.Join(root, "state")
	check(t, os.Mkdir(state, 0o777))
	poolSetup := strings.ReplaceAll(ec2ZpoolScript, "/usr/local/sbin", bin)
	pool, _, found := strings.Cut(ec2EBSScript, "mountpoint -q /mnt/ebs")
	if !found {
		t.Fatal("the EBS script has no mountpoint check")
	}
	pool = strings.ReplaceAll(pool, "/dev/", dev+"/")
	pool = strings.ReplaceAll(pool, "/usr/local/sbin", bin)
	pool = strings.ReplaceAll(pool, "mkdir -p /mnt/ebs", "")
	pool = strings.ReplaceAll(pool, "/etc/fstab", fstab)
	afterCopy := strings.Split(ec2EBSScript, "cp -a /home/ubuntu/. /mnt/ebs/ubuntu/\nfi\n")
	if len(afterCopy) < 2 {
		t.Fatal("the EBS script does not copy the home directory")
	}
	fstabTail, _, _ := strings.Cut(afterCopy[1], "install -d /etc/systemd/system")
	fstabTail = strings.ReplaceAll(fstabTail, "/etc/fstab", fstab)
	combined := "set -euo pipefail\n" + poolSetup + "\n" + pool + "\n" + fstabTail + "\n"
	runScript := func() core.ProcessOutput {
		command := ec2TestCommand("bash", []string{"-c", combined}, []string{
			"PATH=" + bin + string(os.PathListSeparator) + os.Getenv("PATH"),
			"MJ_TEST_DEV=" + dev,
			"MJ_TEST_STATE=" + state,
		})
		output, err := core.RunWithInput(command, nil)
		check(t, err)
		return output
	}

	// Foreign signatures refuse formatting instead of overwriting data.
	check(t, os.WriteFile(filepath.Join(state, "signatures"), []byte("LVM2_member\n"), 0o666))
	refused := runScript()
	if refused.Status.Success() {
		t.Fatal("a disk with foreign signatures was formatted")
	}
	if !strings.Contains(string(refused.Stderr), "Refusing to format") {
		t.Fatalf("%s", refused.Stderr)
	}
	if ec2FixtureExists(filepath.Join(state, "create-calls")) {
		t.Fatal("the pool was created on a disk with foreign signatures")
	}

	// Use the stable volume link for the pool even when the data disk enumerates first.
	check(t, os.Remove(filepath.Join(state, "signatures")))
	first := runScript()
	if !first.Status.Success() {
		t.Fatalf("%s", first.Stderr)
	}
	created, err := os.ReadFile(filepath.Join(state, "create-calls"))
	check(t, err)
	wantCreate := "create -o ashift=12 -O compression=lz4 -O recordsize=128K -O xattr=sa -O dnodesize=auto -O atime=on -O relatime=on -m legacy mjebs " +
		byID + "/nvme-Amazon_Elastic_Block_Store_vol01\n"
	if string(created) != wantCreate {
		t.Fatalf("create calls %q, want %q", created, wantCreate)
	}

	// An imported pool is reused even when the disk has ZFS signatures.
	check(t, os.WriteFile(filepath.Join(state, "signatures"), []byte("gpt\n"), 0o666))
	imported := runScript()
	if !imported.Status.Success() {
		t.Fatalf("%s", imported.Stderr)
	}
	if ec2FixtureExists(filepath.Join(state, "import-call")) {
		t.Fatal("an imported pool was imported again")
	}

	// An exported pool can be recovered through the same EBS volume link.
	check(t, os.Remove(filepath.Join(state, "imported")))
	check(t, os.WriteFile(filepath.Join(state, "exported"), nil, 0o666))
	reimported := runScript()
	if !reimported.Status.Success() {
		t.Fatalf("%s", reimported.Stderr)
	}
	volume := filepath.Join(byID, "nvme-Amazon_Elastic_Block_Store_vol01")
	importCall, err := os.ReadFile(filepath.Join(state, "import-call"))
	check(t, err)
	if want := "import -N -d " + volume + " -d " + volume + "-part1 mjebs\n"; string(importCall) != want {
		t.Fatalf("import call %q, want %q", importCall, want)
	}
	createCalls, err := os.ReadFile(filepath.Join(state, "create-calls"))
	check(t, err)
	if lines := rustLines(string(createCalls)); len(lines) != 1 {
		t.Fatalf("%d create calls", len(lines))
	}
	fstabBody, err := os.ReadFile(fstab)
	check(t, err)
	var fstabLines []string
	for _, line := range rustLines(string(fstabBody)) {
		if !strings.HasPrefix(line, "#") {
			fstabLines = append(fstabLines, line)
		}
	}
	wantFstab := []string{
		"LABEL=cloudimg-rootfs / ext4 defaults 0 1",
		"mjebs /mnt/ebs zfs defaults,x-systemd.requires=zfs-import.target 0 0",
		"/mnt/ebs/tmp /tmp none bind,x-systemd.requires-mounts-for=/mnt/ebs 0 0",
		"/mnt/ebs/ubuntu /home/ubuntu none bind,x-systemd.requires-mounts-for=/mnt/ebs 0 0",
	}
	if !slices.Equal(fstabLines, wantFstab) {
		t.Fatalf("fstab %q, want %q", fstabLines, wantFstab)
	}
}

func TestImageDownloadFailureWarnsAndRegistersTheUsableHost(t *testing.T) {
	if ec2FixtureChild(t, "Warning: dev image predownload failed") {
		return
	}
	fixture := ec2FixtureDirectory(t)
	bin := filepath.Join(fixture, "bin")
	root := core.Ec2RecordsDir()
	ec2FixtureWrite(t, filepath.Join(bin, "nvme"), "")
	ec2FixtureWrite(t, filepath.Join(bin, "fail-image-pull"), "")
	check(t, ec2Create(ec2TestCreateArgs(), root))
	if ec2FixtureExists(filepath.Join(bin, "image-ready")) {
		t.Fatal("a failed download left the image ready")
	}
	record := ec2TestLatest(t, root)
	if record.InstanceID == nil || *record.InstanceID != "i-test" {
		t.Fatalf("instance %v", record.InstanceID)
	}
	directory, err := record.Directory(root)
	check(t, err)
	if !ec2FixtureExists(filepath.Join(directory, "id_ed25519")) {
		t.Fatal("the key is gone")
	}
	config := ec2TestConfig(t)
	machine := ec2TestSSHMachine(t, config, "builder")
	if machine.TargetBuildCache == nil || machine.TargetBuildCache.Directory == nil || *machine.TargetBuildCache.Directory != "/mnt/nvme/mbx" {
		t.Fatalf("build cache %+v", machine.TargetBuildCache)
	}
	podman, isPodman := config.Targets["builder"].(core.TargetTemplateSshPodman)
	if !isPodman || podman.ContainerTemplate.CPUs == nil || *podman.ContainerTemplate.CPUs != "16" ||
		podman.ContainerTemplate.Memory == nil || *podman.ContainerTemplate.Memory != "32g" {
		t.Fatalf("target %#v", config.Targets["builder"])
	}
	check(t, ec2TestDestroy(root, record.Operation, false))
	if len(ec2TestRecords(t, root)) != 0 {
		t.Fatal("the record remains")
	}
	ec2TestExpectInstanceState(t, bin, "terminated")
}

func TestEc2ProvisionPersistsReadySpotHost(t *testing.T) {
	if ec2FixtureChild(t, "") {
		return
	}
	fixture := ec2FixtureDirectory(t)
	ec2FixtureWrite(t, filepath.Join(fixture, "bin", "nvme"), "")
	root := core.Ec2RecordsDir()
	args := ec2TestCreateArgs()
	args.spot = true
	args.autoReplace = true
	check(t, ec2Create(args, root))
	record := ec2TestLatest(t, root)
	if !record.HostReady || !record.AutoReplace || !record.LocalNVMe || record.Platform == nil || *record.Platform != "linux/amd64" || record.PublicIP == nil || *record.PublicIP != "192.0.2.7" || record.EipAllocationID == nil || *record.EipAllocationID != "eipalloc-test" || record.LaunchSpec == nil || record.LaunchSpec.CreatedZone != "us-east-1a" {
		t.Fatalf("incomplete ready record: %+v", record)
	}
}

func TestEc2DestroyValidationPreservesAutoReplacement(t *testing.T) {
	for _, tc := range []struct {
		name   string
		aws    ec2AwsArgs
		forget bool
	}{
		{name: "region", aws: ec2AwsArgs{region: pointer("wrong")}}, {name: "profile", aws: ec2AwsArgs{awsProfile: pointer("wrong")}}, {name: "forget", forget: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			rec := ec2Record{Operation: strings.Repeat("a", 32), Target: "box", Region: "region", Account: "123", State: ec2RecordStateActive, Spot: true, AutoReplace: true}
			check(t, ec2SaveAttempt(&rec, root))
			err := ec2DestroyLocated(ec2CommandDestroy{host: rec.Operation, aws: tc.aws, forgetUncertain: tc.forget}, root, ec2HostLocation{target: rec.Target})
			if err == nil {
				t.Fatal("expected validation error")
			}
			saved := ec2TestLatest(t, root)
			if saved.DestroyRequested {
				t.Fatal("validation disarmed replacement")
			}
		})
	}
}

func TestEc2DestroyForgetPendingAllocation(t *testing.T) {
	root := t.TempDir()
	rec := ec2Record{Operation: strings.Repeat("a", 32), Target: "box", Region: "region", State: ec2RecordStateActive, EipAllocationPending: true}
	check(t, ec2SaveAttempt(&rec, root))
	check(t, ec2DestroyLocated(ec2CommandDestroy{host: rec.Operation, forgetUncertain: true}, root, ec2HostLocation{target: rec.Target}))
	_, err := os.Stat(filepath.Join(root, rec.Operation))
	if !os.IsNotExist(err) {
		t.Fatalf("record remains: %v", err)
	}
}

func TestEc2ExactOperationIgnoresCorruptSibling(t *testing.T) {
	root := t.TempDir()
	rec := ec2Record{Operation: strings.Repeat("a", 32), Target: "healthy", Region: "region", State: ec2RecordStateActive}
	check(t, ec2SaveAttempt(&rec, root))
	bad := strings.Repeat("b", 32)
	check(t, os.MkdirAll(filepath.Join(root, bad), 0700))
	check(t, os.WriteFile(filepath.Join(root, bad, "resources.json"), []byte("bad json"), 0600))
	got, err := ec2FindRecord(root, rec.Operation)
	if err != nil || got == nil || got.Operation != rec.Operation {
		t.Fatalf("find %+v %v", got, err)
	}
	location, err := ec2LocateHost(ec2CommandDestroy{host: rec.Operation}, root)
	if err != nil || location.target != "healthy" {
		t.Fatalf("location %+v %v", location, err)
	}
	if _, err := ec2FindRecord(root, "healthy"); err == nil {
		t.Fatal("target selector ignored corruption")
	}
	if _, err := ec2LocateHost(ec2CommandDestroy{host: "healthy"}, root); err == nil {
		t.Fatal("location selector ignored corruption")
	}
	if _, err := ec2FindRecord(root, bad); err == nil {
		t.Fatal("corrupt exact operation accepted")
	}
}

func TestEc2KeepBucketValidationBeforeProvision(t *testing.T) {
	for _, tc := range []struct {
		bucket string
		keep   bool
	}{{"s3://bad..name", false}, {"off", true}} {
		args := ec2TestCreateArgs()
		args.keepBucket = &tc.bucket
		args.keepS3 = tc.keep
		if err := ec2Create(args, t.TempDir()); err == nil {
			t.Fatalf("accepted %q", tc.bucket)
		}
	}
}

func TestEc2DestroySessionGuard(t *testing.T) {
	for _, name := range []string{"force", "detached", "replacement", "record-terminated", "store-terminated", "missing-db", "forget", "preparing", "cleaned"} {
		t.Run(name, func(t *testing.T) {
			if ec2FixtureChild(t, "") {
				return
			}
			root := core.Ec2RecordsDir()
			check(t, ec2Create(ec2TestCreateArgs(), root))
			record := ec2TestLatest(t, root)
			args := ec2CommandDestroy{host: record.Operation}
			if name == "missing-db" {
				if _, err := os.Stat(store.DatabasePath()); !os.IsNotExist(err) {
					t.Fatalf("expected missing database: %v", err)
				}
				check(t, ec2Destroy(args, root))
				if _, err := os.Stat(store.DatabasePath()); !os.IsNotExist(err) {
					t.Fatalf("destroy created store: %v", err)
				}
				return
			}
			operation := record.Operation
			if name == "replacement" {
				operation = strings.Repeat("b", 32)
			}
			identity := filepath.Join(root, operation, "id_ed25519")
			states := []core.SessionState{"running", "parked", "closing"}
			if name == "detached" {
				states = []core.SessionState{"lost", "stopped"}
			}
			for _, state := range states {
				s := store.TestSession(string(state)+"-session", "project")
				s.State = state
				s.AdditionalMounts = nil
				s.TargetTemplateID = record.Target
				s.Target = core.TargetLocatorSshPodman{Host: record.Target, ContainerID: s.ID, WorkspaceStorage: core.PodmanWorkspaceLocatorContainerLayer{}}
				if state == core.SessionStateStopped {
					s.Target = nil
				}
				rt := core.TargetRuntimeSettingsFromTemplate(core.TargetTemplateLocalBare{})
				rt.Kind = "ssh-podman"
				rt.Connection = core.TargetConnectionSsh{SSH: core.SshConnection{Host: record.Target, IdentityFile: &identity}}
				s.TargetRuntime = &rt
				check(t, store.SaveSessionTo(store.DatabasePath(), &s))
			}
			switch name {
			case "force":
				bin := filepath.Join(ec2FixtureDirectory(t), "bin")
				err := ec2TestMustFail(t, ec2Destroy(args, root))
				for _, part := range []string{record.Operation, record.Target, "running-  running", "parked-s  parked", "closing-  suspending", "test session", "--force"} {
					if !strings.Contains(err.Error(), part) {
						t.Errorf("missing %q in %v", part, err)
					}
				}
				if ec2TestLatest(t, root).DestroyRequested {
					t.Fatal("refusal disarmed replacement")
				}
				ec2TestExpectInstanceState(t, bin, "running")
				args.force = true
				check(t, ec2Destroy(args, root))
				ec2TestExpectInstanceState(t, bin, "terminated")
				return
			case "record-terminated":
				record.InstanceTerminated = true
			case "store-terminated":
				check(t, store.RecordEc2Termination(store.Ec2TerminatedOperationRecord{Operation: record.Operation}))
			case "forget":
				record.EipAllocationPending = true
				args.forgetUncertain = true
			case "preparing":
				record.State = ec2RecordStatePreparing
			case "cleaned":
				record.State = ec2RecordStateCleanedUp
			}
			check(t, record.Save(root))
			check(t, ec2Destroy(args, root))
		})
	}
}

func TestEc2DestroyClaimSurvivesTerminationFailure(t *testing.T) {
	if ec2FixtureChild(t, "") {
		return
	}
	root := core.Ec2RecordsDir()
	bin := filepath.Join(ec2FixtureDirectory(t), "bin")
	check(t, ec2Create(ec2TestCreateArgs(), root))
	record := ec2TestLatest(t, root)
	check(t, store.InstallIsolatedTestWriter().Shutdown())
	ec2FixtureWrite(t, filepath.Join(bin, "fail-terminate"), "")
	err := ec2TestMustFail(t, ec2TestDestroy(root, record.Operation, false))
	if !strings.Contains(err.Error(), "TerminateInstances") {
		t.Fatal(err)
	}
	if err := store.Ec2LaunchBlockedRefusal(record.Operation, record.Target); err == nil || !strings.Contains(err.Error(), "being destroyed") {
		t.Fatalf("launch after failed termination: %v", err)
	}
	ec2FixtureRemove(t, filepath.Join(bin, "fail-terminate"))
	check(t, ec2TestDestroy(root, record.Operation, false))
	if err := store.Ec2PlacementRefusal(record.Operation, record.Target); err == nil || !strings.Contains(err.Error(), "terminated or replaced") {
		t.Fatalf("placement after termination: %v", err)
	}
}

func TestEc2DestroyForceWithDamagedStore(t *testing.T) {
	if ec2FixtureChild(t, "") {
		return
	}
	root := core.Ec2RecordsDir()
	bin := filepath.Join(ec2FixtureDirectory(t), "bin")
	check(t, ec2Create(ec2TestCreateArgs(), root))
	record := ec2TestLatest(t, root)
	check(t, os.MkdirAll(filepath.Dir(store.DatabasePath()), 0700))
	check(t, os.WriteFile(store.DatabasePath(), []byte("not sqlite"), 0600))
	err := ec2TestMustFail(t, ec2TestDestroy(root, record.Operation, false))
	if !strings.Contains(err.Error(), "--force") || ec2TestLatest(t, root).DestroyRequested {
		t.Fatalf("damaged store: %v", err)
	}
	ec2TestExpectInstanceState(t, bin, "running")
	guard, err := controller.ControllerStoreGuardAcquire()
	check(t, err)
	defer guard.Drop()
	forced := ec2CommandDestroy{host: record.Operation, force: true}
	err = ec2TestMustFail(t, ec2Destroy(forced, root))
	if !strings.Contains(err.Error(), "daemon owns the store") || ec2TestLatest(t, root).DestroyRequested {
		t.Fatalf("force bypassed live controller: %v", err)
	}
	ec2TestExpectInstanceState(t, bin, "running")
	guard.Drop()
	check(t, ec2Destroy(forced, root))
	ec2TestExpectInstanceState(t, bin, "terminated")
	saved := ec2TestLatest(t, root)
	if !saved.InstanceTerminated || saved.State != ec2RecordStateCleanedUp || ec2FixtureExists(filepath.Join(root, record.Operation, "id_ed25519")) {
		t.Fatalf("expected only termination evidence: %+v", saved)
	}
}

func TestEc2DestroyFirstBootFence(t *testing.T) {
	for _, bootFirst := range []bool{false, true} {
		name := "destroy-first"
		if bootFirst {
			name = "daemon-first"
		}
		t.Run(name, func(t *testing.T) {
			t.Setenv("MJ_DATA_DIR", t.TempDir())
			t.Setenv("MJ_CONFIG_DIR", t.TempDir())
			root := core.Ec2RecordsDir()
			record := ec2Record{Target: "box", Operation: strings.Repeat("e", 32), State: ec2RecordStateActive, Region: "region"}
			if !bootFirst {
				check(t, ec2BeginDestroy(&record, root, false, false))
				if first, err := isFirstLaunch(); err != nil || !first {
					t.Fatalf("destroy lost first launch: %v %v", first, err)
				}
			}
			fence, err := controller.AcquireDaemonStoreFence()
			check(t, err)
			defer fence.Drop()
			guard, err := controller.ControllerStoreGuardAcquire()
			check(t, err)
			defer guard.Drop()
			done := make(chan error, 1)
			if bootFirst {
				go func() { done <- ec2BeginDestroy(&record, root, false, false) }()
			}
			writer, err := guard.StartDatabaseWriter()
			check(t, err)
			defer writer.Shutdown()
			fence.Drop()
			if bootFirst {
				check(t, <-done)
			} else {
				saved := ec2TestLatest(t, root)
				if !saved.DestroyRequested {
					t.Fatal("missing destroy request at startup")
				}
				check(t, store.RecordEc2DestroyRequested(saved.Operation, saved.Target))
			}
			if err := store.Ec2PlacementRefusal(record.Operation, record.Target); err == nil || !strings.Contains(err.Error(), "being destroyed") {
				t.Fatalf("placement after startup: %v", err)
			}
		})
	}
}

func TestEc2DestroyValidatesDiscoveredOperationBeforeClaim(t *testing.T) {
	t.Setenv("MJ_DATA_DIR", t.TempDir())
	writer := store.InstallIsolatedTestWriter()
	defer writer.Shutdown()
	rec := ec2Record{Target: "box", Operation: "invalid", State: ec2RecordStateActive}
	if err := ec2BeginDestroy(&rec, t.TempDir(), false, true); err == nil || rec.DestroyRequested {
		t.Fatalf("invalid operation: %v", err)
	}
	check(t, store.Ec2PlacementRefusal(rec.Operation, rec.Target))
}
