// Port of the tail of mj-controller/src/controller/move_session/tests.rs
// that tests the direct peer route (`mod direct_peer_route`), the retained
// source stop (`mod retained_source_stop`) and the sealed continuity of a
// Move (lines 3959-4648).

package controller

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

const tdHostKey = "ssh-ed25519 AAAAhost"

// Answers each host's one probe call with `home`, a host key and, for
// container hosts, the discovered host worker; records every call.
type tdProbeExecutor struct {
	core.CommandExecutorDefaults
	// Substring of the SSH destination -> stdout of the probe.
	replies map[string]string
	mu      sync.Mutex
	calls   []string
}

func newTDProbeExecutor(replies []tdProbeReply) *tdProbeExecutor {
	executor := &tdProbeExecutor{replies: map[string]string{}}
	for _, reply := range replies {
		out := fmt.Sprintf("/home/ubuntu\n%s\n", tdHostKey)
		if reply.worker != nil {
			out += *reply.worker
		}
		out += "\n"
		executor.replies[reply.host] = out
	}
	return executor
}

type tdProbeReply struct {
	host   string
	worker *string
}

func tdWorker(path string) *string { return &path }

func (p *tdProbeExecutor) Calls() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return slices.Clone(p.calls)
}

func (p *tdProbeExecutor) Execute(command *core.CommandSpec) (core.CommandOutput, error) {
	line := strings.Join(command.Args, " ")
	p.mu.Lock()
	p.calls = append(p.calls, line)
	p.mu.Unlock()
	// A BTreeMap iterates in key order.
	hosts := make([]string, 0, len(p.replies))
	for host := range p.replies {
		hosts = append(hosts, host)
	}
	slices.Sort(hosts)
	stdout := []byte{}
	for _, host := range hosts {
		if strings.Contains(line, host) {
			stdout = []byte(p.replies[host])
			break
		}
	}
	return core.CommandOutput{Status: 0, Stdout: stdout, Stderr: []byte{}}, nil
}

func (p *tdProbeExecutor) ExecuteCleanup(command *core.CommandSpec) (core.CommandOutput, error) {
	return p.Execute(command)
}

func (p *tdProbeExecutor) ExecuteCleanupWithTimeout(command *core.CommandSpec, _ time.Duration) (core.CommandOutput, error) {
	return p.ExecuteCleanup(command)
}

func (p *tdProbeExecutor) ExecuteWithStdin(command *core.CommandSpec, _ io.Reader) (core.CommandOutput, error) {
	return p.Execute(command)
}

func (p *tdProbeExecutor) ExecuteWithoutDeadline(command *core.CommandSpec) (core.CommandOutput, error) {
	return p.Execute(command)
}

func (p *tdProbeExecutor) ExecuteWithStdinWithoutDeadline(command *core.CommandSpec, input io.Reader) (core.CommandOutput, error) {
	return p.ExecuteWithStdin(command, input)
}

func (p *tdProbeExecutor) CancellationRequestedWithoutDeadline() bool { return false }

func (p *tdProbeExecutor) PauseDeadline() *core.DeadlinePause { return core.DeadlinePauseNone() }

// In-memory EC2 API; any rule call is a test failure.
type tdFakeEc2 struct {
	instances map[string]Ec2InstanceNetwork
}

func (f *tdFakeEc2) AuthorizeIngress(*Ec2GrantKey, *Ec2GrantRoute, string) error {
	panic("building a peer config never changes security groups")
}

func (f *tdFakeEc2) RevokeIngress(*Ec2GrantKey, *Ec2GrantRoute) error {
	panic("building a peer config never changes security groups")
}

func (f *tdFakeEc2) DescribeIngressRules(string, *string, *string) ([]Ec2IngressRule, error) {
	panic("building a peer config never reads security groups")
}

func (f *tdFakeEc2) DescribeInstance(instanceID string, _ *string, _ *string) (Ec2InstanceNetwork, error) {
	network, ok := f.instances[instanceID]
	if !ok {
		return Ec2InstanceNetwork{}, Ec2ApiErrorOther{Value: fmt.Sprintf("no instance %s", instanceID)}
	}
	return network, nil
}

func tdStr(value string) *string { return &value }

func tdNetwork(vpc string, private string, public string, sg string) Ec2InstanceNetwork {
	return Ec2InstanceNetwork{
		VpcID:            tdStr(vpc),
		PrivateIP:        tdStr(private),
		PublicIP:         tdStr(public),
		SecurityGroupIDs: []string{sg},
	}
}

func tdSSH(destination string) *core.SshTarget {
	return &core.SshTarget{Destination: destination, SSHArgs: []string{}}
}

func tdPodman(destination string) *core.TargetsTargetLocator {
	return &core.TargetsTargetLocator{
		Kind:             core.TargetsTargetLocatorSshPodman,
		SSH:              tdSSH(destination),
		ContainerID:      "c1",
		WorkspaceStorage: core.TargetsPodmanWorkspaceLocator{},
		BorrowedFrom:     nil,
	}
}

func tdNitro(destination string) *core.TargetsTargetLocator {
	return &core.TargetsTargetLocator{
		Kind:         core.TargetsTargetLocatorSshNitro,
		SSH:          tdSSH(destination),
		ContainerID:  "vm1",
		BorrowedFrom: nil,
	}
}

// (host, instance id, region, AWS profile) of one record.
type tdKnownInstance struct {
	host       string
	instanceID string
	region     string
	awsProfile *string
}

// Records name `i-src` / `i-dst` by SSH destination host.
func tdEc2Records(locator *core.TargetsTargetLocator, known []tdKnownInstance) (core.Ec2InstanceRef, bool) {
	switch locator.Kind {
	case core.TargetsTargetLocatorSshPodman, core.TargetsTargetLocatorSshNitro, core.TargetsTargetLocatorSshBare:
	default:
		return core.Ec2InstanceRef{}, false
	}
	for _, record := range known {
		if strings.HasSuffix(locator.SSH.Destination, record.host) {
			return core.Ec2InstanceRef{
				InstanceID: record.instanceID,
				Region:     record.region,
				Account:    nil,
				AwsProfile: cloneOptionalString(record.awsProfile),
			}, true
		}
	}
	return core.Ec2InstanceRef{}, false
}

func tdBuild(source *core.TargetsTargetLocator, destination *core.TargetsTargetLocator, executor *tdProbeExecutor, ec2 *tdFakeEc2, known []tdKnownInstance) (DirectPeerConfig, bool) {
	return tryBuildDirectPeerConfig(
		"op-1",
		source,
		"/work/src",
		destination,
		"/work/dst",
		KeepTransferOptions{},
		executor,
		ec2,
		func(locator *core.TargetsTargetLocator) (core.Ec2InstanceRef, bool) {
			return tdEc2Records(locator, known)
		},
	)
}

func tdGrant(sg string, cidr string, region *string, profile *string) *Ec2GrantTarget {
	grant := NewEc2GrantTarget(Ec2GrantKeySSH(sg, cidr), NewEc2GrantRoute(region, profile))
	return &grant
}

func tdAssertGrant(t *testing.T, name string, got *Ec2GrantTarget, want *Ec2GrantTarget) {
	t.Helper()
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("%s = %+v, want %+v", name, got, want)
	}
}

const (
	tdSrcBin = "/home/ubuntu/.local/share/hel/workers/worker-binaries/abc/hel"
	tdDstBin = "/home/ubuntu/.local/share/hel/microvm/hel"
)

func TestPodmanAndNitroHostsInOneVpcTalkOverPrivateIpsWithPerGrantScope(t *testing.T) {
	executor := newTDProbeExecutor([]tdProbeReply{{"54.0.0.1", tdWorker(tdSrcBin)}, {"54.0.0.2", tdWorker(tdDstBin)}})
	ec2 := &tdFakeEc2{instances: map[string]Ec2InstanceNetwork{
		"i-src": tdNetwork("vpc-1", "10.0.0.5", "54.0.0.1", "sg-src"),
		"i-dst": tdNetwork("vpc-1", "10.0.0.6", "54.0.0.2", "sg-dst"),
	}}
	peer, ok := tdBuild(
		tdPodman("ubuntu@54.0.0.1"),
		tdNitro("ubuntu@54.0.0.2"),
		executor,
		ec2,
		[]tdKnownInstance{
			{"54.0.0.1", "i-src", "us-east-2", tdStr("team")},
			{"54.0.0.2", "i-dst", "us-east-2", tdStr("team")},
		},
	)
	if !ok {
		t.Fatal("podman and nitro hosts support direct Move")
	}

	if got := len(executor.Calls()); got != 2 {
		t.Fatalf("one SSH probe per host, no extras: %d calls", got)
	}
	if peer.SourceAddress != "10.0.0.5" {
		t.Fatalf("SourceAddress = %q", peer.SourceAddress)
	}
	if peer.DestinationAddress != "10.0.0.6" {
		t.Fatalf("DestinationAddress = %q", peer.DestinationAddress)
	}
	if peer.DestinationSSHDestination != "ubuntu@10.0.0.6" {
		t.Fatalf("DestinationSSHDestination = %q", peer.DestinationSSHDestination)
	}
	if peer.SourceSSHDestination != "ubuntu@10.0.0.5" {
		t.Fatalf("SourceSSHDestination = %q", peer.SourceSSHDestination)
	}
	scoped := func(sg string, cidr string) *Ec2GrantTarget {
		return tdGrant(sg, cidr, tdStr("us-east-2"), tdStr("team"))
	}
	tdAssertGrant(t, "DestinationEC2Grant", peer.DestinationEC2Grant, scoped("sg-dst", "10.0.0.5/32"))
	tdAssertGrant(t, "SourceEC2Grant", peer.SourceEC2Grant, scoped("sg-src", "10.0.0.6/32"))
	// Stream commands run in the container; authorized_keys on the host.
	if peer.SourceWorkerBin != "/work/src/hel" {
		t.Fatalf("SourceWorkerBin = %q", peer.SourceWorkerBin)
	}
	if peer.DestinationWorkerBin != "/work/dst/hel" {
		t.Fatalf("DestinationWorkerBin = %q", peer.DestinationWorkerBin)
	}
	if peer.SourceHostWorkerBin != tdSrcBin {
		t.Fatalf("SourceHostWorkerBin = %q", peer.SourceHostWorkerBin)
	}
	if peer.DestinationHostWorkerBin != tdDstBin {
		t.Fatalf("DestinationHostWorkerBin = %q", peer.DestinationHostWorkerBin)
	}
}

func TestOtherVpcOrRegionUsesPublicIpsWithEachSidesRegionAndProfile(t *testing.T) {
	executor := newTDProbeExecutor([]tdProbeReply{{"54.0.0.1", tdWorker(tdSrcBin)}, {"54.0.0.2", tdWorker(tdSrcBin)}})
	ec2 := &tdFakeEc2{instances: map[string]Ec2InstanceNetwork{
		"i-src": tdNetwork("vpc-1", "10.0.0.5", "54.0.0.1", "sg-src"),
		"i-dst": tdNetwork("vpc-2", "10.1.0.5", "54.0.0.2", "sg-dst"),
	}}
	peer, ok := tdBuild(
		tdPodman("ubuntu@54.0.0.1"),
		tdPodman("ubuntu@54.0.0.2"),
		executor,
		ec2,
		[]tdKnownInstance{
			{"54.0.0.1", "i-src", "us-east-2", tdStr("a")},
			{"54.0.0.2", "i-dst", "eu-west-1", nil},
		},
	)
	if !ok {
		t.Fatal("the Move goes direct")
	}
	if peer.SourceAddress != "54.0.0.1" {
		t.Fatalf("SourceAddress = %q", peer.SourceAddress)
	}
	if peer.DestinationAddress != "54.0.0.2" {
		t.Fatalf("DestinationAddress = %q", peer.DestinationAddress)
	}
	if peer.DestinationSSHDestination != "ubuntu@54.0.0.2" {
		t.Fatalf("DestinationSSHDestination = %q", peer.DestinationSSHDestination)
	}
	tdAssertGrant(t, "DestinationEC2Grant", peer.DestinationEC2Grant,
		tdGrant("sg-dst", "54.0.0.1/32", tdStr("eu-west-1"), nil))
	tdAssertGrant(t, "SourceEC2Grant", peer.SourceEC2Grant,
		tdGrant("sg-src", "54.0.0.2/32", tdStr("us-east-2"), tdStr("a")))
}

func TestOneSidedEc2GrantsOnlyForALiteralIpv4PeerNeverAHostname(t *testing.T) {
	ec2 := &tdFakeEc2{instances: map[string]Ec2InstanceNetwork{
		"i-dst": tdNetwork("vpc-1", "10.0.0.6", "54.0.0.2", "sg-dst"),
	}}
	known := []tdKnownInstance{{"54.0.0.2", "i-dst", "us-east-2", nil}}
	withIP, ok := tdBuild(
		tdPodman("ubuntu@203.0.113.7"),
		tdPodman("ubuntu@54.0.0.2"),
		newTDProbeExecutor([]tdProbeReply{{"203.0.113.7", tdWorker(tdSrcBin)}, {"54.0.0.2", tdWorker(tdSrcBin)}}),
		ec2,
		known,
	)
	if !ok {
		t.Fatal("the Move with a literal IPv4 source goes direct")
	}
	tdAssertGrant(t, "DestinationEC2Grant", withIP.DestinationEC2Grant,
		tdGrant("sg-dst", "203.0.113.7/32", tdStr("us-east-2"), nil))
	if withIP.SourceEC2Grant != nil {
		t.Fatalf("SourceEC2Grant = %+v, want none", withIP.SourceEC2Grant)
	}

	withName, ok := tdBuild(
		tdPodman("ubuntu@build.example.com"),
		tdPodman("ubuntu@54.0.0.2"),
		newTDProbeExecutor([]tdProbeReply{
			{"build.example.com", tdWorker(tdSrcBin)},
			{"54.0.0.2", tdWorker(tdSrcBin)},
		}),
		ec2,
		known,
	)
	if !ok {
		t.Fatal("the Move with a named source goes direct")
	}
	if withName.DestinationEC2Grant != nil {
		t.Fatalf("a hostname is not a CIDR: DestinationEC2Grant = %+v", withName.DestinationEC2Grant)
	}
}

func TestDescribeFailureLeavesThatEndpointWithoutAGrantInsteadOfFailingTheMove(t *testing.T) {
	peer, ok := tdBuild(
		tdPodman("ubuntu@203.0.113.7"),
		tdPodman("ubuntu@54.0.0.2"),
		newTDProbeExecutor([]tdProbeReply{{"203.0.113.7", tdWorker(tdSrcBin)}, {"54.0.0.2", tdWorker(tdSrcBin)}}),
		&tdFakeEc2{},
		[]tdKnownInstance{{"54.0.0.2", "i-gone", "us-east-2", nil}},
	)
	if !ok {
		t.Fatal("the Move still goes direct")
	}
	if peer.DestinationEC2Grant != nil {
		t.Fatalf("DestinationEC2Grant = %+v, want none", peer.DestinationEC2Grant)
	}
}

func TestDockerAppleAndWorkerlessContainerHostsKeepTheDaemonStream(t *testing.T) {
	docker := &core.TargetsTargetLocator{
		Kind:         core.TargetsTargetLocatorSshDocker,
		SSH:          tdSSH("ubuntu@h1"),
		ContainerID:  "c",
		BorrowedFrom: nil,
	}
	apple := &core.TargetsTargetLocator{
		Kind:         core.TargetsTargetLocatorSshAppleContainer,
		SSH:          tdSSH("ubuntu@h2"),
		ContainerID:  "c",
		BorrowedFrom: nil,
	}
	executor := newTDProbeExecutor([]tdProbeReply{
		{"h1", tdWorker(tdSrcBin)},
		{"h2", tdWorker(tdSrcBin)},
		{"h3", tdWorker(tdSrcBin)},
		{"h4", nil},
	})
	ec2 := &tdFakeEc2{}
	if _, ok := tdBuild(docker, tdPodman("ubuntu@h3"), executor, ec2, nil); ok {
		t.Fatal("a Docker source keeps the daemon stream")
	}
	if _, ok := tdBuild(tdPodman("ubuntu@h3"), apple, executor, ec2, nil); ok {
		t.Fatal("an Apple container destination keeps the daemon stream")
	}
	if calls := executor.Calls(); len(calls) != 0 {
		t.Fatalf("unsupported targets are not probed: %v", calls)
	}
	// No runnable host worker on the container host (e.g. another CPU
	// architecture than the container's): fall back, do not guess a path.
	if _, ok := tdBuild(tdPodman("ubuntu@h3"), tdNitro("ubuntu@h4"), executor, ec2, nil); ok {
		t.Fatal("a container host without a runnable host worker keeps the daemon stream")
	}
}

func TestContainerProbeDiscoversTheHostWorkerInTheSameSshCall(t *testing.T) {
	executor := newTDProbeExecutor([]tdProbeReply{{"h1", tdWorker(tdSrcBin)}, {"h2", tdWorker(tdDstBin)}})
	if _, ok := tdBuild(tdPodman("ubuntu@h1"), tdNitro("ubuntu@h2"), executor, &tdFakeEc2{}, nil); !ok {
		t.Fatal("podman and nitro hosts support direct Move")
	}
	calls := executor.Calls()
	if len(calls) != 2 {
		t.Fatalf("calls = %d, want 2: %v", len(calls), calls)
	}
	find := func(host string) string {
		index := slices.IndexFunc(calls, func(call string) bool { return strings.Contains(call, host) })
		if index < 0 {
			t.Fatalf("no probe call names %s: %v", host, calls)
		}
		return calls[index]
	}
	podmanProbe := find("h1")
	nitroProbe := find("h2")
	if !strings.Contains(podmanProbe, "worker-binaries") {
		t.Fatalf("podman probe lacks worker-binaries: %s", podmanProbe)
	}
	if strings.Contains(podmanProbe, "microvm/hel") {
		t.Fatalf("podman probe names microvm/hel: %s", podmanProbe)
	}
	if !strings.Contains(nitroProbe, ".local/share/hel/microvm/hel") {
		t.Fatalf("nitro probe lacks microvm/hel: %s", nitroProbe)
	}
	if !strings.Contains(nitroProbe, "worker-binaries") {
		t.Fatalf("nitro probe lacks worker-binaries: %s", nitroProbe)
	}
	for _, probe := range []string{podmanProbe, nitroProbe} {
		if !strings.Contains(probe, "worker authorized-keys --help") {
			t.Fatal(probe)
		}
	}
}

func tdKey(comment string) core.GrantedMoveKey {
	return core.GrantedMoveKey{
		Host:               "h",
		Comment:            comment,
		PrivateKeyPath:     nil,
		KnownHostsPath:     nil,
		AuthorizedKeysPath: nil,
		WorkerBin:          nil,
		SSHTarget:          nil,
	}
}

func TestCleanTransferDropsOnlyThisAttemptsKeysAndDirtyKeepsAll(t *testing.T) {
	peer := func(dirty bool) *DirectPeerConfig {
		executor := newTDProbeExecutor([]tdProbeReply{{"h1", tdWorker(tdSrcBin)}, {"h2", tdWorker(tdDstBin)}})
		peer, ok := tdBuild(tdPodman("ubuntu@h1"), tdNitro("ubuntu@h2"), executor, &tdFakeEc2{}, nil)
		if !ok {
			t.Fatal("podman and nitro hosts support direct Move")
		}
		if dirty {
			markCleanupDirtyForTest(&peer)
		}
		return &peer
	}
	keys := func() []core.GrantedMoveKey {
		return []core.GrantedMoveKey{tdKey("carried"), tdKey("this-1"), tdKey("this-2")}
	}
	comments := func(keys []core.GrantedMoveKey) []string {
		out := []string{}
		for _, key := range keys {
			out = append(out, key.Comment)
		}
		return out
	}

	clean := keys()
	if !dropCredentialsRemovedByTransfer(&clean, 1, peer(false)) {
		t.Fatal("a clean transfer drops this attempt's keys")
	}
	if got := comments(clean); !slices.Equal(got, []string{"carried"}) {
		t.Fatalf("clean keys = %v, want [carried]", got)
	}

	dirty := keys()
	if dropCredentialsRemovedByTransfer(&dirty, 1, peer(true)) {
		t.Fatal("a dirty transfer keeps every key")
	}
	if len(dirty) != 3 {
		t.Fatalf("dirty keys = %d, want 3", len(dirty))
	}

	noPeer := []core.GrantedMoveKey{tdKey("carried")}
	if dropCredentialsRemovedByTransfer(&noPeer, 1, nil) {
		t.Fatal("no peer drops nothing")
	}
	if len(noPeer) != 1 {
		t.Fatalf("keys without a peer = %d, want 1", len(noPeer))
	}
}

// The retained-source stop before a Move retry keeps the 15-second cleanup
// bound on every command and the executor's own cancellation: a person's
// cancel ends it (it is not marked shutdown-only), and so does shutdown.
type tdBoundedProbe struct {
	core.CommandExecutorDefaults
	cancelled bool
	mu        sync.Mutex
	bounds    []tdBound
}

type tdBound struct {
	timeout      time.Duration
	shutdownOnly bool
}

func (b *tdBoundedProbe) Bounds() []tdBound {
	b.mu.Lock()
	defer b.mu.Unlock()
	return slices.Clone(b.bounds)
}

func (b *tdBoundedProbe) Execute(*core.CommandSpec) (core.CommandOutput, error) {
	return core.CommandOutput{}, errors.New("the stop must run through the bounded cleanup path")
}

func (b *tdBoundedProbe) ExecuteCleanup(command *core.CommandSpec) (core.CommandOutput, error) {
	return b.Execute(command)
}

func (b *tdBoundedProbe) ExecuteCleanupWithTimeout(command *core.CommandSpec, timeout time.Duration) (core.CommandOutput, error) {
	b.mu.Lock()
	b.bounds = append(b.bounds, tdBound{timeout: timeout, shutdownOnly: command.IsShutdownOnly()})
	b.mu.Unlock()
	if b.cancelled && !command.IsShutdownOnly() {
		return core.CommandOutput{}, fmt.Errorf("operation cancelled while %s", command.Purpose)
	}
	return core.CommandOutput{Status: 0, Stdout: []byte{}, Stderr: []byte{}}, nil
}

func (b *tdBoundedProbe) ExecuteWithStdin(command *core.CommandSpec, _ io.Reader) (core.CommandOutput, error) {
	return b.Execute(command)
}

func (b *tdBoundedProbe) ExecuteWithoutDeadline(command *core.CommandSpec) (core.CommandOutput, error) {
	return b.Execute(command)
}

func (b *tdBoundedProbe) ExecuteWithStdinWithoutDeadline(command *core.CommandSpec, input io.Reader) (core.CommandOutput, error) {
	return b.ExecuteWithStdin(command, input)
}

func (b *tdBoundedProbe) CancellationRequestedWithoutDeadline() bool { return b.cancelled }

func (b *tdBoundedProbe) PauseDeadline() *core.DeadlinePause { return core.DeadlinePauseNone() }

func TestStopKeepsTheCleanupBoundAndTheExecutorsCancellation(t *testing.T) {
	backend := &core.TargetsTargetLocator{
		Kind:       core.TargetsTargetLocatorLocalBare,
		WorkerRoot: core.LocalPathFixture("/tmp/mj-retained-source-stop/retained-session"),
	}
	if runtime.GOOS == "windows" {
		// A Windows controller stops its own machine's worker directly, not
		// through the executor whose bound and cancellation this test reads.
		worker := "retained-session"
		backend = &core.TargetsTargetLocator{
			Kind:      core.TargetsTargetLocatorSshBare,
			SSH:       &core.SshTarget{Destination: "user@retained.example", SSHArgs: []string{}},
			Workspace: "/w",
			WorkerID:  &worker,
		}
	}
	probe := &tdBoundedProbe{}
	if err := stopRetainedSourceWorker(backend, "retained-session", probe); err != nil {
		t.Fatal(err)
	}
	bounds := probe.Bounds()
	if len(bounds) == 0 {
		t.Fatal("the stop ran no bounded command")
	}
	for _, bound := range bounds {
		if bound != (tdBound{timeout: 15 * time.Second, shutdownOnly: false}) {
			t.Fatalf("%+v", bounds)
		}
	}

	cancelled := &tdBoundedProbe{cancelled: true}
	err := stopRetainedSourceWorker(backend, "retained-session", cancelled)
	if err == nil {
		t.Fatal("a cancelled stop succeeded")
	}
	if text := alternateErrorText(err); !strings.Contains(text, "operation cancelled") {
		t.Fatal(text)
	}
}

func TestMoveSessionSealedContinuitySurvivesConfigChangesAndAbsentNativeIdentity(t *testing.T) {
	stateA := sampleMoveTarget("source")
	stateB := sampleMoveTarget("destination")
	transferRoute := core.TransferRouteSameHost
	op := core.MoveOperation{
		AcceptedOrigins:              nil,
		QuotaStopReason:              nil,
		QuotaCompletedCommandID:      nil,
		QuotaContinuation:            nil,
		PreparedDestination:          nil,
		AcceptedPreparation:          nil,
		AcknowledgeInterruption:      false,
		TransferRoute:                &transferRoute,
		Consent:                      core.SuspendConsent{},
		SkipKeepPaths:                []string{"cache/big.bin"},
		GrantedKeys:                  []core.GrantedMoveKey{},
		GrantedEc2Rules:              []core.GrantedEc2Rule{},
		InPlaceContinuationCommandID: nil,
		InPlaceState:                 core.InPlaceMoveState{Kind: core.InPlaceMoveStateUnfenced},
		DeferredEnvironmentChanges:   []string{},
		SourceSnapshot:               nil,
		SourceCheckpointOnly:         false,
		InPlace:                      false,
		OperationID:                  "op-cross-1",
		Selection: core.MoveSelection{
			Consent:                 core.SuspendConsent{},
			SkipKeepPaths:           []string{"cache/big.bin"},
			ClearResourceAllocation: false,
			SessionID:               "s1",
			ProfileID:               ctlStr("p2"),
			TargetTemplateID:        ctlStr("podman"),
			AdditionalMounts:        nil,
			ResourceAllocation:      nil,
			Subagents:               nil,

			OracleChoice: nil,
		},
		SourceProfileID:             "p1",
		SourceTargetTemplateID:      "local",
		SourceTarget:                stateA,
		SourceNativeSessionID:       nil,
		InheritedResourceAllocation: nil,
		InheritedAdditionalMounts:   []core.AdditionalMount{},
		SourceAdditionalMounts:      []core.AdditionalMount{},
		SourceResourceAllocation:    nil,
		DestinationTarget:           stateB,
		DestinationNativeSessionID:  nil,
		DestinationStoreID:          ctlStr("store-dest"),
		ConfigurationFingerprint:    "",
		Checkpoint:                  nil,
		RecoverySession:             nil,
		Queue:                       core.ResumeQueueDispositionDiscard,
		Phase:                       core.MovePhaseDestinationStarting,
		QueueAdmissionStarted:       false,
		QueueAdmissionFinished:      false,
		CancellationRequested:       false,
		CreatedAt:                   "2026-11-21T00:00:00Z",
		UpdatedAt:                   "2026-11-21T00:00:00Z",
		Error:                       nil,
	}
	dir := t.TempDir()
	config := core.DefaultConfig()
	if config.Profiles == nil {
		config.Profiles = map[string]core.HarnessProfile{}
	}
	config.Profiles["p1"] = core.NewHarnessProfile(core.HarnessKindCodex, filepath.Join(dir, "p1"))
	config.Profiles["p2"] = core.NewHarnessProfile(core.HarnessKindClaude, filepath.Join(dir, "p2"))
	session := sampleSessionRecord(t, core.SessionStateRunning, sampleMoveTarget("source"))
	session.ID = "s1"
	session.LastProfile = "p1"
	session.NativeSessionID = nil
	controller := Controller{Config: config, State: core.NewStateState()}
	controller.State.Sessions.Insert("s1", session)
	selection, err := json.Marshal(op.Selection)
	if err != nil {
		t.Fatal(err)
	}
	preparationJSON, err := json.Marshal(map[string]any{
		"selection":                 json.RawMessage(selection),
		"source_profile_id":         "p1",
		"source_target_template_id": "local",
		"cross_harness":             false,
		"active":                    false,
		"queued_commands":           []any{},
		"fingerprint":               "sealed",
		"operation_id":              "sealed",
	})
	if err != nil {
		t.Fatal(err)
	}
	var preparation core.MovePreparation
	if err := json.Unmarshal(preparationJSON, &preparation); err != nil {
		t.Fatal(err)
	}
	op.AcceptedPreparation = &preparation
	continuity, err := controller.moveNativeContinuity(&op)
	if err != nil {
		t.Fatal(err)
	}
	if !continuity {
		t.Fatal("a sealed same-harness preparation keeps native continuity")
	}
	if err := controller.applyInPlaceDestination(&op); err != nil {
		t.Fatal(err)
	}
	if native := controller.State.Sessions.Index("s1").NativeSessionID; native != nil {
		t.Fatalf("native session id = %q, want none", *native)
	}
	controller.State.Sessions.GetMut("s1").NativeSessionID = ctlStr("thread")
	if err := controller.applyInPlaceDestination(&op); err != nil {
		t.Fatal(err)
	}
	if native := controller.State.Sessions.Index("s1").NativeSessionID; native == nil || *native != "thread" {
		t.Fatalf("native session id = %v, want thread", native)
	}
	op.AcceptedPreparation.CrossHarness = true
	if err := controller.applyInPlaceDestination(&op); err != nil {
		t.Fatal(err)
	}
	if native := controller.State.Sessions.Index("s1").NativeSessionID; native != nil {
		t.Fatalf("native session id = %q, want none", *native)
	}
	op.AcceptedPreparation = nil
	continuity, err = controller.moveNativeContinuity(&op)
	if err != nil {
		t.Fatal(err)
	}
	if continuity {
		t.Fatal("a cross-harness Move without a sealed preparation loses native continuity")
	}
}
