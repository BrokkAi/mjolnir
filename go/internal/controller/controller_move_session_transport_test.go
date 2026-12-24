// Port of the `#[cfg(test)]` block of
// mj-controller/src/controller/move_session/transport.rs.

package controller

import (
	"bytes"
	"crypto/sha256"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode"

	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// markCleanupDirtyForTest is `mark_cleanup_dirty_for_test`: simulate a failed
// credential removal for tests in sibling files.
func markCleanupDirtyForTest(peer *DirectPeerConfig) {
	peer.Cleanup.markDirty()
}

// transferSameHostStream is the `#[cfg(all(test, unix))]`
// `transfer_same_host_stream`.
func transferSameHostStream(source *core.TargetsTargetLocator, sourcePath string, destination *core.TargetsTargetLocator, destinationPath string, expectedSHA256 string, executor core.CommandExecutor, peer *DirectPeerConfig) error {
	_, err := transferSameHostStreamConfig(source, sourcePath, destination, destinationPath, expectedSHA256, executor, peer.workerStreamConfig())
	return err
}

func transportSSHBare(destination string) core.TargetsTargetLocator {
	return core.TargetsTargetLocator{
		Kind:      core.TargetsTargetLocatorSshBare,
		SSH:       &core.SshTarget{Destination: destination, SSHArgs: []string{}},
		Workspace: "/w",
	}
}

func transportSHA256(payload []byte) string {
	sum := sha256.Sum256(payload)
	return core.LowerHex(sum[:])
}

func transportWrite(t *testing.T, path string, data []byte) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0o644); err != nil {
		t.Fatal(err)
	}
}

func transportRead(t *testing.T, path string) []byte {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func TestPreviewRouteIsReadOnlyAndClassifiesSameVsCrossHost(t *testing.T) {
	localBare := core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorLocalBare, WorkerRoot: "/tmp/a"}
	localPodman := core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorLocalPodman, ContainerID: "c1"}
	sshA := transportSSHBare("user@host-a")
	sshB := transportSSHBare("user@host-b")

	if got := PreviewTransferRoute(&localBare, &localPodman); got != core.RoutePreviewSameHost {
		t.Fatalf("local bare to local podman = %v, want SameHost", got)
	}
	if got := PreviewTransferRoute(&sshA, &sshA); got != core.RoutePreviewSameHost {
		t.Fatalf("one ssh host = %v, want SameHost", got)
	}
	if got := PreviewTransferRoute(&sshA, &sshB); got != core.RoutePreviewDirectOrDaemonStream {
		t.Fatalf("two ssh hosts = %v, want DirectOrDaemonStream", got)
	}
}

func TestSameHostPipeTransfersOver128KiBAndVerifiesSha256(t *testing.T) {
	dir := t.TempDir()
	srcArchive := filepath.Join(dir, "src.hel.zip")
	dstArchive := filepath.Join(dir, "dst/dst.hel.zip")

	payload := make([]byte, 192*1024)
	for i := range payload {
		payload[i] = byte(i % 251)
	}
	transportWrite(t, srcArchive, payload)
	sha := transportSHA256(payload)

	src := core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorLocalBare, WorkerRoot: dir}
	dst := core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorLocalBare, WorkerRoot: dir}

	route, err := TransferArchive(&src, srcArchive, &dst, dstArchive, sha, core.ProcessExecutor{})
	if err != nil {
		t.Fatalf("same-host transfer: %v", err)
	}
	if route != core.TransferRouteSameHost {
		t.Fatalf("route = %v, want SameHost", route)
	}
	if got := transportRead(t, dstArchive); !bytes.Equal(got, payload) {
		t.Fatalf("destination archive differs: %d bytes, want %d", len(got), len(payload))
	}
}

// twoHostLocalStreamPipe is `TwoHostLocalStreamPipe`: a StreamPipe that strips
// `ssh ... <remote_cmd>` down to `bash -c <remote_cmd>` and delegates to the
// real bounded-64 KiB [`ProcessStreamPipe`].
type twoHostLocalStreamPipe struct{}

func (twoHostLocalStreamPipe) unwrapSSH(spec *core.CommandSpec) *core.CommandSpec {
	if spec.Program == "ssh" {
		remoteCmd := ""
		if len(spec.Args) > 0 {
			remoteCmd = spec.Args[len(spec.Args)-1]
		}
		unwrapped := core.NewCommandSpec("bash", []string{"-c", remoteCmd})
		return &unwrapped
	}
	unwrapped := core.NewCommandSpec(spec.Program, spec.Args)
	return &unwrapped
}

func (p twoHostLocalStreamPipe) Pipe(source *core.CommandSpec, destination *core.CommandSpec, expectedSHA256 *string) error {
	inner := NewProcessStreamPipe(core.ProcessExecutor{})
	return inner.Pipe(p.unwrapSSH(source), p.unwrapSSH(destination), expectedSHA256)
}

func (p twoHostLocalStreamPipe) PipeCaptureStdout(source *core.CommandSpec, destination *core.CommandSpec, expectedSHA256 *string) ([]byte, error) {
	return defaultPipeCaptureStdout(p, source, destination, expectedSHA256)
}

func TestDaemonStreamFallbackTransfersOver128KiBWithZeroDaemonDiskFiles(t *testing.T) {
	dir := t.TempDir()
	srcArchive := filepath.Join(dir, "src.hel.zip")
	dstArchive := filepath.Join(dir, "dst.hel.zip")
	daemonDir := filepath.Join(dir, "daemon-disk-watch")
	if err := os.MkdirAll(daemonDir, 0o755); err != nil {
		t.Fatal(err)
	}

	payload := make([]byte, 160*1024)
	for i := range payload {
		payload[i] = byte((i * 13) % 251)
	}
	transportWrite(t, srcArchive, payload)
	sha := transportSHA256(payload)

	src := transportSSHBare("user@host-a")
	dst := transportSSHBare("user@host-b")

	if err := TransferDaemonStreamWithPipe(&src, srcArchive, &dst, dstArchive, sha, twoHostLocalStreamPipe{}); err != nil {
		t.Fatalf("daemon stream transfer: %v", err)
	}

	if got := transportRead(t, dstArchive); !bytes.Equal(got, payload) {
		t.Fatalf("destination archive differs: %d bytes, want %d", len(got), len(payload))
	}
	entries, err := os.ReadDir(daemonDir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Fatalf("daemon stream must not write temporary archive files to daemon disk, found %d", len(entries))
	}
}

func TestForcedSshCommandsQuotePathsWithSpacesAndRejectUnsafeChars(t *testing.T) {
	bare := core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorLocalBare, WorkerRoot: "/w"}
	keepDest := "/work/.mj/keep/sess 1"
	receive, err := FormatForcedReceiveCommand(&bare, "/opt/my worker/mj-worker", "/var/tmp/my archive.hel.zip", strings.Repeat("a", 64), &keepDest)
	if err != nil {
		t.Fatalf("format receive: %v", err)
	}
	for _, want := range []string{"'/opt/my worker/mj-worker'", "'/var/tmp/my archive.hel.zip'", "--keep-dir '/work/.mj/keep/sess 1'"} {
		if !strings.Contains(receive, want) {
			t.Fatalf("receive command %q lacks %q", receive, want)
		}
	}
	if strings.Contains(receive, `"`) {
		t.Fatalf("receive command %q contains a double quote", receive)
	}
	if strings.Contains(receive, `\`) {
		t.Fatalf("receive command %q contains a backslash", receive)
	}

	keepDir := "/src/.mj/keep/sess 1"
	export, err := FormatForcedExportCommand(&bare, "/opt/my worker/mj-worker", "/var/tmp/my archive.hel.zip", &keepDir, []string{"big file.bin", "cache/tmp"})
	if err != nil {
		t.Fatalf("format export: %v", err)
	}
	for _, want := range []string{
		"'/opt/my worker/mj-worker'", "'/var/tmp/my archive.hel.zip'", "--keep-dir '/src/.mj/keep/sess 1'",
		"--skip 'big file.bin'", "--skip 'cache/tmp'",
	} {
		if !strings.Contains(export, want) {
			t.Fatalf("export command %q lacks %q", export, want)
		}
	}
	if strings.Contains(export, `"`) {
		t.Fatalf("export command %q contains a double quote", export)
	}
	if strings.Contains(export, `\`) {
		t.Fatalf("export command %q contains a backslash", export)
	}

	// Container-backed targets must wrap export and receive in `<engine> exec -i <container>`.
	podman := core.TargetsTargetLocator{
		Kind:        core.TargetsTargetLocatorSshPodman,
		SSH:         &core.SshTarget{Destination: "user@pod", SSHArgs: []string{}},
		ContainerID: "ctr-pod-1",
	}
	docker := core.TargetsTargetLocator{
		Kind:        core.TargetsTargetLocatorSshDocker,
		SSH:         &core.SshTarget{Destination: "user@doc", SSHArgs: []string{}},
		ContainerID: "ctr-doc-2",
	}
	podmanExport, err := FormatForcedExportCommand(&podman, "/usr/local/bin/mj-worker", "/workspace/archive.hel.zip", nil, nil)
	if err != nil {
		t.Fatalf("podman export: %v", err)
	}
	if !strings.HasPrefix(podmanExport, "podman exec -i 'ctr-pod-1' ") {
		t.Fatalf("podman export = %q", podmanExport)
	}

	dockerReceive, err := FormatForcedReceiveCommand(&docker, "/usr/local/bin/mj-worker", "/workspace/archive.hel.zip", strings.Repeat("b", 64), nil)
	if err != nil {
		t.Fatalf("docker receive: %v", err)
	}
	if !strings.HasPrefix(dockerReceive, "docker exec -i 'ctr-doc-2' ") {
		t.Fatalf("docker receive = %q", dockerReceive)
	}

	if _, err := FormatForcedExportCommand(&bare, "mj-worker", "/tmp/bad\"path", nil, nil); err == nil {
		t.Fatal("a double quote in the archive path must be rejected")
	}
	if _, err := FormatForcedReceiveCommand(&bare, "mj-worker", "/tmp/bad\npath", "abc", nil); err == nil {
		t.Fatal("a newline in the archive path must be rejected")
	}
}

func TestDaemonStreamPipeDoesNotHangWhenDestinationExitsEarly(t *testing.T) {
	dir := t.TempDir()
	srcFile := filepath.Join(dir, "big.bin")
	// >256 KiB payload so the source process would block on a full 64 KiB
	// pipe if `src_stdout` were not closed and `src_child` terminated.
	transportWrite(t, srcFile, bytes.Repeat([]byte{0xAB}, 300*1024))

	sourceSpec := core.NewCommandSpec("cat", []string{"--", srcFile})
	destSpec := core.NewCommandSpec("bash", []string{"-c", "exit 1"})

	pipe := NewProcessStreamPipe(core.ProcessExecutor{})
	zeros := strings.Repeat("0", 64)
	done := make(chan error, 1)
	go func() { done <- pipe.Pipe(&sourceSpec, &destSpec, &zeros) }()
	var err error
	select {
	case err = <-done:
	case <-time.After(time.Minute):
		t.Fatal("early destination exit must return Err without hanging")
	}
	if err == nil {
		t.Fatal("early destination exit must return Err without hanging")
	}
	if !strings.Contains(err.Error(), "daemon-stream") {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestDirectSshCommandDisablesControlMasterAndControlPath(t *testing.T) {
	cmd := FormatDirectSSHCommand("/tmp/mj-move-op1.key", "/tmp/mj-move-op1.known_hosts", "mj-move-peer-op1", "user@peer")
	for _, want := range []string{
		"-o ControlMaster=no", "-o ControlPath=none", "-o ControlPersist=no",
		"-o IdentitiesOnly=yes", "-o StrictHostKeyChecking=yes",
	} {
		if !strings.Contains(cmd, want) {
			t.Fatalf("ssh command %q lacks %q", cmd, want)
		}
	}
}

func TestSshNitroUsesMicrovmEngineShellWords(t *testing.T) {
	nitro := core.TargetsTargetLocator{
		Kind:        core.TargetsTargetLocatorSshNitro,
		SSH:         &core.SshTarget{Destination: "ec2-user@nitro-host", SSHArgs: []string{}},
		ContainerID: "vm-123",
	}
	expectedWords := core.EngineShellWords(core.MicrovmEngine)
	shellExport, err := FormatShellExportCommand(&nitro, "/usr/local/bin/mj-worker", "/workspace/archive.hel.zip", nil, nil)
	if err != nil {
		t.Fatalf("nitro shell export: %v", err)
	}
	if !strings.HasPrefix(shellExport, expectedWords+" exec -i 'vm-123' ") {
		t.Fatalf("unexpected nitro shell export: %s", shellExport)
	}
	if strings.Contains(shellExport, "nitro exec") {
		t.Fatalf("nitro shell export names the old engine: %s", shellExport)
	}

	forcedReceive, err := FormatForcedReceiveCommand(&nitro, "/usr/local/bin/mj-worker", "/workspace/archive.hel.zip", strings.Repeat("c", 64), nil)
	if err != nil {
		t.Fatalf("nitro forced receive: %v", err)
	}
	if !strings.HasPrefix(forcedReceive, "sudo -n ") {
		t.Fatalf("forced receive = %q", forcedReceive)
	}
	if !strings.Contains(forcedReceive, " microvm exec -i 'vm-123' ") {
		t.Fatalf("forced receive = %q", forcedReceive)
	}
	if strings.Contains(forcedReceive, "nitro exec") {
		t.Fatalf("forced receive names the old engine: %s", forcedReceive)
	}
	if strings.Contains(forcedReceive, `"`) {
		t.Fatalf("forced receive contains a double quote: %s", forcedReceive)
	}
}

func TestProcessStreamPipeAppliesEnvCwdAndRemoteSpecsCarrySshSession(t *testing.T) {
	dir := t.TempDir()
	dstFile := filepath.Join(dir, "env-out.txt")
	// The source reads this file by a relative name, which proves its working
	// directory whatever spelling its shell gives that directory (Git for
	// Windows' bash says `/tmp/...` for the Windows temporary directory).
	transportWrite(t, filepath.Join(dir, "cwd-marker"), []byte(dir))

	srcSpec := core.NewCommandSpec("bash", []string{"-c", `printf '%s:' "$MJ_TEST_VAR" && cat cwd-marker`})
	srcSpec.Env["MJ_TEST_VAR"] = "hello-pipe"
	srcSpec.Cwd = &dir

	dstSpec := core.NewCommandSpec("bash", []string{"-c", "cat > " + shellQuote(dstFile)})

	pipe := NewProcessStreamPipe(core.ProcessExecutor{})
	if err := pipe.Pipe(&srcSpec, &dstSpec, nil); err != nil {
		t.Fatalf("pipe with env and cwd: %v", err)
	}
	written := string(transportRead(t, dstFile))
	if !strings.HasPrefix(written, "hello-pipe:") {
		t.Fatalf("written = %q, want the variable first", written)
	}
	if !strings.HasSuffix(written, ":"+dir) {
		t.Fatalf("written = %q, want the working directory's marker last", written)
	}

	// Verify remote SSH locators produce specs carrying `ssh_session: Some(_)`.
	sshTarget := transportSSHBare("user@remote-host")
	remoteSpec := core.LocatorCommand(core.SshTrafficClassBulk, &sshTarget, []string{"cat", "--", "/tmp/a"})
	if remoteSpec.SSHSession == nil {
		t.Fatal("remote SSH CommandSpec must carry ssh_session for ProcessStreamPipe leasing")
	}
}

// failingTransferFakeEc2 is `FailingTransferFakeEc2`.
type failingTransferFakeEc2 struct {
	rules *async.Mutex[map[string][]Ec2IngressRule]
}

func newFailingTransferFakeEc2() *failingTransferFakeEc2 {
	return &failingTransferFakeEc2{rules: async.NewMutex(map[string][]Ec2IngressRule{})}
}

func (f *failingTransferFakeEc2) AuthorizeIngress(key *Ec2GrantKey, _ *Ec2GrantRoute, description string) error {
	f.rules.With(func(rules *map[string][]Ec2IngressRule) {
		(*rules)[key.SecurityGroupID] = append((*rules)[key.SecurityGroupID], Ec2IngressRule{
			Port: key.Port, CidrIP: key.CidrIP, Description: &description,
		})
	})
	return nil
}

func (f *failingTransferFakeEc2) RevokeIngress(key *Ec2GrantKey, _ *Ec2GrantRoute) error {
	var result error
	f.rules.With(func(rules *map[string][]Ec2IngressRule) {
		list := (*rules)[key.SecurityGroupID]
		before := len(list)
		kept := list[:0:0]
		for _, rule := range list {
			if !(rule.Port == key.Port && rule.CidrIP == key.CidrIP) {
				kept = append(kept, rule)
			}
		}
		(*rules)[key.SecurityGroupID] = kept
		if len(kept) == before {
			result = Ec2ApiErrorNotFound{}
		}
	})
	return result
}

func (f *failingTransferFakeEc2) DescribeIngressRules(groupID string, _ *string, _ *string) ([]Ec2IngressRule, error) {
	var rules []Ec2IngressRule
	f.rules.With(func(all *map[string][]Ec2IngressRule) { rules = slices.Clone((*all)[groupID]) })
	return rules, nil
}

func (f *failingTransferFakeEc2) DescribeInstance(instanceID string, _ *string, _ *string) (Ec2InstanceNetwork, error) {
	return Ec2InstanceNetwork{}, Ec2ApiErrorOther{Value: "no instance " + instanceID}
}

// transportTestExecutor is a `CommandExecutor` whose every method runs one
// function: the Rust fakes of these tests forward each execute variant to
// `execute`, and streamed stdin is accepted and dropped.
type transportTestExecutor struct {
	core.CommandExecutorDefaults
	run func(command *core.CommandSpec) (core.CommandOutput, error)
}

func (e *transportTestExecutor) Execute(command *core.CommandSpec) (core.CommandOutput, error) {
	return e.run(command)
}

func (e *transportTestExecutor) ExecuteCleanup(command *core.CommandSpec) (core.CommandOutput, error) {
	return e.Execute(command)
}

func (e *transportTestExecutor) ExecuteCleanupWithTimeout(command *core.CommandSpec, _ time.Duration) (core.CommandOutput, error) {
	return e.ExecuteCleanup(command)
}

func (e *transportTestExecutor) ExecuteWithStdin(command *core.CommandSpec, _ io.Reader) (core.CommandOutput, error) {
	return e.Execute(command)
}

func (e *transportTestExecutor) ExecuteWithoutDeadline(command *core.CommandSpec) (core.CommandOutput, error) {
	return e.Execute(command)
}

func (e *transportTestExecutor) ExecuteWithStdinWithoutDeadline(command *core.CommandSpec, input io.Reader) (core.CommandOutput, error) {
	return e.ExecuteWithStdin(command, input)
}

func (e *transportTestExecutor) CancellationRequestedWithoutDeadline() bool { return false }

func (e *transportTestExecutor) PauseDeadline() *core.DeadlinePause { return core.DeadlinePauseNone() }

type recordedTransportCommand struct {
	purpose string
	args    []string
}

// midTransferFailExecutor is `MidTransferFailExecutor`.
type midTransferFailExecutor struct {
	transportTestExecutor
	mu               sync.Mutex
	recordedPurposes []string
	recordedArgs     []recordedTransportCommand
	// A command purpose whose execution exits non-zero, besides the stream.
	failingPurpose *string
}

func newMidTransferFailExecutor() *midTransferFailExecutor {
	executor := &midTransferFailExecutor{}
	executor.run = executor.execute
	return executor
}

func newFailingMidTransferFailExecutor(purpose string) *midTransferFailExecutor {
	executor := newMidTransferFailExecutor()
	executor.failingPurpose = &purpose
	return executor
}

func (e *midTransferFailExecutor) execute(command *core.CommandSpec) (core.CommandOutput, error) {
	purpose := command.Purpose
	e.mu.Lock()
	e.recordedPurposes = append(e.recordedPurposes, purpose)
	e.recordedArgs = append(e.recordedArgs, recordedTransportCommand{purpose: purpose, args: slices.Clone(command.Args)})
	e.mu.Unlock()
	if e.failingPurpose != nil && *e.failingPurpose == purpose {
		return core.CommandOutput{Status: 1, Stdout: []byte{}, Stderr: []byte("simulated cleanup failure")}, nil
	}
	if purpose == "direct push Move stream" {
		return core.CommandOutput{Status: 255, Stdout: []byte{}, Stderr: []byte("simulated mid-transfer SSH disconnect")}, nil
	}
	return core.CommandOutput{Status: 0, Stdout: []byte{}, Stderr: []byte{}}, nil
}

func midfailFixture(dir string) (core.TargetsTargetLocator, core.TargetsTargetLocator, DirectPeerConfig) {
	peer := DirectPeerConfig{
		OperationID:               "op-midfail",
		SourceAddress:             "10.0.0.1",
		DestinationAddress:        "10.0.0.2",
		DestinationSSHDestination: "user@dst",
		SourceSSHDestination:      "user@src",
		DestinationHostKey:        "ssh-ed25519 AAAA",
		SourceHostKey:             "ssh-ed25519 BBBB",
		SourceStageDir:            filepath.Join(dir, "src-stage"),
		DestinationStageDir:       filepath.Join(dir, "dst-stage"),
		DestinationAuthorizedKeys: filepath.Join(dir, "dst-auth-keys"),
		SourceAuthorizedKeys:      filepath.Join(dir, "src-auth-keys"),
		SourceWorkerBin:           "mj-worker",
		DestinationWorkerBin:      "mj-worker",
		SourceHostWorkerBin:       "/host/src-hel",
		DestinationHostWorkerBin:  "/host/dst-hel",
		DestinationEC2Grant: &Ec2GrantTarget{
			Key:   Ec2GrantKeySSH("sg-dst", "10.0.0.1/32"),
			Route: Ec2GrantRoute{},
		},
		SourceEC2Grant: nil,
		Keep:           KeepTransferOptions{},
		Cleanup:        NewDirectCleanupTracker(),
	}
	return transportSSHBare("user@src"), transportSSHBare("user@dst"), peer
}

func midfailPush(t *testing.T, executor *midTransferFailExecutor, dir string) (DirectPeerConfig, *failingTransferFakeEc2, error) {
	t.Helper()
	fakeEc2 := newFailingTransferFakeEc2()
	grantStore := NewInMemoryGrantStore()
	mgr := NewEc2GrantManager[Ec2GrantStore, Ec2SecurityGroupClient](&grantStore, fakeEc2, "daemon-test",
		Ec2GrantConfig{Backoff: time.Millisecond, MaxWaitAttempts: 2})
	src, dst, peer := midfailFixture(dir)
	_, _, err := tryDirectPush(&src, "/tmp/src.hel.zip", &dst, "/tmp/dst.hel.zip", strings.Repeat("a", 64), executor, &peer, &mgr)
	if got := grantStore.Snapshot(); len(got) != 0 {
		t.Fatalf("grant store = %+v, want empty", got)
	}
	return peer, fakeEc2, err
}

func TestMidTransferFailureCleansUpKeyKnownHostsAuthorizedKeysAndEc2Grant(t *testing.T) {
	dir := t.TempDir()
	executor := newMidTransferFailExecutor()
	peer, fakeEc2, err := midfailPush(t, executor, dir)
	if err == nil {
		t.Fatal("mid-transfer failure must return Err")
	}
	if !strings.Contains(err.Error(), "direct push failed") {
		t.Fatalf("error = %v, want direct push failed", err)
	}

	// EC2 grant must have been revoked and removed from store.
	rules, err := fakeEc2.DescribeIngressRules("sg-dst", nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(rules) != 0 {
		t.Fatalf("EC2 ingress rule must be revoked on mid-transfer failure, got %+v", rules)
	}

	// Cleanup commands for authorized_keys and stage files must have run,
	// and `authorized-keys` must run the host binary, not the container's.
	executor.mu.Lock()
	purposes := slices.Clone(executor.recordedPurposes)
	recorded := slices.Clone(executor.recordedArgs)
	executor.mu.Unlock()
	if !slices.Contains(purposes, "remove temporary Move authorized_keys entry") {
		t.Fatalf("no authorized_keys removal ran: %v", purposes)
	}
	if !slices.Contains(purposes, "remove temporary Move SSH key and known_hosts") {
		t.Fatalf("no stage file removal ran: %v", purposes)
	}
	for _, command := range recorded {
		if strings.Contains(command.purpose, "authorized_keys") {
			// The remote command line is one string: the host binary runs
			// `worker authorized-keys`, never the container's `mj-worker`.
			line := strings.Join(command.args, " ")
			if !strings.Contains(line, "'/host/dst-hel' 'worker' 'authorized-keys'") {
				t.Fatalf("%s: %s", command.purpose, line)
			}
			if strings.Contains(line, "'mj-worker' 'worker' 'authorized-keys'") {
				t.Fatal(line)
			}
		}
	}
	if !peer.Cleanup.IsClean() {
		t.Fatal("every removal exited zero, so the caller may skip the recovery cleanup")
	}
}

func TestFailedCredentialRemovalMarksTheTransferCleanupDirty(t *testing.T) {
	for _, failing := range []string{
		"remove temporary Move authorized_keys entry",
		"remove temporary Move SSH key and known_hosts",
	} {
		dir := t.TempDir()
		executor := newFailingMidTransferFailExecutor(failing)
		peer, _, err := midfailPush(t, executor, dir)
		if err == nil {
			t.Fatalf("%s: the push must fail", failing)
		}
		if peer.Cleanup.IsClean() {
			t.Fatalf("%s failing must keep the recovery cleanup", failing)
		}
	}
}

func TestNitroForcedCommandsAreValidAuthorizedKeysCommands(t *testing.T) {
	nitro := core.TargetsTargetLocator{
		Kind:        core.TargetsTargetLocatorSshNitro,
		SSH:         &core.SshTarget{Destination: "ubuntu@203.0.113.9", SSHArgs: []string{}},
		ContainerID: "vm-1",
	}
	keepDest := "/work/keep"
	receive, err := FormatForcedReceiveCommand(&nitro, "/work/hel", "/work/archive.hel.zip", strings.Repeat("a", 64), &keepDest)
	if err != nil {
		t.Fatal(err)
	}
	export, err := FormatForcedExportCommand(&nitro, "/work/hel", "/work/archive.hel.zip", &keepDest, []string{"skip.txt"})
	if err != nil {
		t.Fatal(err)
	}
	for _, command := range []string{receive, export} {
		if !strings.HasPrefix(command, "sudo -n $HOME/.local/share/hel/microvm/hel microvm exec -i ") {
			t.Fatalf("%s", command)
		}
		if strings.ContainsFunc(command, func(r rune) bool { return unicode.IsControl(r) || r == '"' || r == '\\' }) {
			t.Fatalf("%s", command)
		}
	}
}

func TestCleanupInterruptedMoveCredentialsRevokesRemoteAuthorizedKeysAndStageFiles(t *testing.T) {
	var mu sync.Mutex
	var commands []recordedTransportCommand
	newExecutor := func() *transportTestExecutor {
		return &transportTestExecutor{run: func(command *core.CommandSpec) (core.CommandOutput, error) {
			mu.Lock()
			defer mu.Unlock()
			commands = append(commands, recordedTransportCommand{purpose: command.Purpose, args: slices.Clone(command.Args)})
			return core.CommandOutput{Status: 0, Stdout: []byte{}, Stderr: []byte{}}, nil
		}}
	}
	src := transportSSHBare("user@src.example.com")
	dst := transportSSHBare("user@dst.example.com")
	str := func(value string) *string { return &value }
	keys := []core.GrantedMoveKey{
		{
			Host:               "src.example.com",
			Comment:            "mj-move-op-crash",
			PrivateKeyPath:     str("/home/u/.cache/mjolnir/move-stage/mj-move-op-crash.key"),
			KnownHostsPath:     str("/home/u/.cache/mjolnir/move-stage/mj-move-op-crash.known_hosts"),
			AuthorizedKeysPath: str("/home/u/.ssh/authorized_keys"),
			WorkerBin:          str("/home/u/.local/share/mjolnir/workers/s1/hel"),
			SSHTarget:          nil,
		},
		{
			Host:               "dst.example.com",
			Comment:            "mj-move-op-crash",
			PrivateKeyPath:     str("/home/u/.cache/mjolnir/move-stage/mj-move-op-crash.pull.key"),
			KnownHostsPath:     str("/home/u/.cache/mjolnir/move-stage/mj-move-op-crash.pull.known_hosts"),
			AuthorizedKeysPath: str("/home/u/.ssh/authorized_keys"),
			WorkerBin:          str("/home/u/.local/share/mjolnir/workers/s1/hel"),
			SSHTarget:          &core.SshTarget{Destination: "user@dst.example.com", SSHArgs: []string{}},
		},
	}
	executor := newExecutor()
	remaining := cleanupInterruptedMoveCredentials("op-different", keys, []*core.TargetsTargetLocator{&src, &dst}, executor, nil)
	if len(remaining) != 0 {
		t.Fatalf("all remote credentials should be revoked, left %+v", remaining)
	}
	mu.Lock()
	recorded := slices.Clone(commands)
	mu.Unlock()
	if len(recorded) != 4 {
		t.Fatalf("expected 2 authorized-keys remove + 2 rm -f: %+v", recorded)
	}
	anyArg := func(args []string, text string) bool {
		return slices.ContainsFunc(args, func(arg string) bool { return strings.Contains(arg, text) })
	}
	matches := func(purpose string, texts ...string) bool {
		for _, command := range recorded {
			if command.purpose != purpose {
				continue
			}
			all := true
			for _, text := range texts {
				all = all && anyArg(command.args, text)
			}
			if all {
				return true
			}
		}
		return false
	}
	const removeAuthorized = "remove temporary Move authorized_keys entry"
	const removeFiles = "remove temporary Move SSH key and known_hosts"
	if !matches(removeAuthorized, "src.example.com", "authorized-keys", "op-crash") {
		t.Fatalf("no revoke for the source host: %+v", recorded)
	}
	if !matches(removeAuthorized, "dst.example.com", "authorized-keys", "op-crash") {
		t.Fatalf("no revoke for the destination host: %+v", recorded)
	}
	if !matches(removeFiles, "src.example.com", "mj-move-op-crash.key") {
		t.Fatalf("no stage file removal for the source host: %+v", recorded)
	}
	if !matches(removeFiles, "dst.example.com", "mj-move-op-crash.pull.key") {
		t.Fatalf("no stage file removal for the destination host: %+v", recorded)
	}

	// Self-contained `ssh_target` revokes even when no candidate targets exist
	// (e.g. after source retirement or carry-over onto a newer Move).
	mu.Lock()
	commands = nil
	mu.Unlock()
	deferredExecutor := newExecutor()
	deferredRemaining := cleanupInterruptedMoveCredentials("op-later-move", keys[1:2], nil, deferredExecutor, nil)
	if len(deferredRemaining) != 0 {
		t.Fatalf("deferred remaining = %+v, want none", deferredRemaining)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(commands) != 2 {
		t.Fatalf("deferred commands = %+v, want 2", commands)
	}
}
