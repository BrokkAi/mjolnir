// Tests of mj-session-runtime/src/checkpoint_transfer/tests.rs.

package sessionruntime

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/checkpoint"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
)

const (
	ctSession = "018f9dd2-a3b4-7c8d-9000-123456789abc"
	ctNative  = "0190aabb-ccdd-7eef-9000-abcdef012345"
)

// ctExecutor is a command executor whose Execute is a function. The other
// methods are the defaults of Rust's `CommandExecutor` with no deadline.
type ctExecutor struct {
	core.CommandExecutorDefaults
	execute func(*core.CommandSpec) (core.CommandOutput, error)
}

func (e *ctExecutor) PauseDeadline() *core.DeadlinePause { return core.DeadlinePauseNone() }

func (e *ctExecutor) CancellationRequestedWithoutDeadline() bool { return e.CancellationRequested() }

func (e *ctExecutor) ExecuteWithoutDeadline(command *core.CommandSpec) (core.CommandOutput, error) {
	return e.Execute(command)
}

func (e *ctExecutor) ExecuteWithStdinWithoutDeadline(command *core.CommandSpec, input io.Reader) (core.CommandOutput, error) {
	return e.ExecuteWithStdin(command, input)
}

func (e *ctExecutor) ExecuteCleanup(command *core.CommandSpec) (core.CommandOutput, error) {
	return e.Execute(command)
}

func (e *ctExecutor) ExecuteCleanupWithTimeout(command *core.CommandSpec, _ time.Duration) (core.CommandOutput, error) {
	return e.ExecuteCleanup(command)
}

func (e *ctExecutor) Execute(command *core.CommandSpec) (core.CommandOutput, error) {
	return e.execute(command)
}

func ctSSH() *core.SshTarget {
	return &core.SshTarget{Destination: "dev@example.test", SSHArgs: []string{"-p", "2222"}}
}

func ctLocators(t *testing.T) []*core.TargetsTargetLocator {
	t.Helper()
	name, err := core.ResourceName(ctSession)
	if err != nil {
		t.Fatal(err)
	}
	return []*core.TargetsTargetLocator{
		{Kind: core.TargetsTargetLocatorLocalBare, WorkerRoot: core.LocalPathFixture("/var/lib/hel/workers/" + ctSession)},
		{Kind: core.TargetsTargetLocatorLocalPodman, ContainerID: name},
		{Kind: core.TargetsTargetLocatorAppleContainer, ContainerID: name},
		{
			Kind: core.TargetsTargetLocatorAwsEc2, Profile: "default", Region: "us-east-1",
			InstanceID: "i-0123456789abcdef0", SSH: ctSSH(), Workspace: "~/hel/" + ctSession,
		},
		{Kind: core.TargetsTargetLocatorSshBare, SSH: ctSSH(), Workspace: "~/hel/" + ctSession},
		{Kind: core.TargetsTargetLocatorSshPodman, SSH: ctSSH(), ContainerID: name},
	}
}

func ctSSHDockerLocator(t *testing.T) *core.TargetsTargetLocator {
	t.Helper()
	name, err := core.ResourceName(ctSession)
	if err != nil {
		t.Fatal(err)
	}
	return &core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorSshDocker, SSH: ctSSH(), ContainerID: name}
}

func ctMustMkdirAll(t *testing.T, path string) {
	t.Helper()
	if err := os.MkdirAll(path, 0o755); err != nil {
		t.Fatal(err)
	}
}

func ctMustWrite(t *testing.T, path string, contents []byte) {
	t.Helper()
	if err := os.WriteFile(path, contents, 0o644); err != nil {
		t.Fatal(err)
	}
}

func ctMustRead(t *testing.T, path string) []byte {
	t.Helper()
	contents, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return contents
}

func ctMustSHA256(t *testing.T, path string) string {
	t.Helper()
	digest, err := checkpoint.CheckpointSha256(path)
	if err != nil {
		t.Fatal(err)
	}
	return digest
}

func ctExists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

// ctFixture is a Codex session with one native rollout and one repository
// "app" with a base commit and an origin; it returns the spec and the output
// path of its checkpoint archive.
func ctFixture(t *testing.T, temp string) (checkpoint.CheckpointExportSpec, string) {
	t.Helper()
	workerRoot := filepath.Join(temp, "worker", ctSession)
	ctMustMkdirAll(t, workerRoot)
	harnessHome := filepath.Join(temp, "codex")
	native := filepath.Join(harnessHome, "sessions/2026/08/09")
	ctMustMkdirAll(t, native)
	ctMustWrite(t, filepath.Join(native, "rollout-"+ctNative+".jsonl"), []byte("native"))
	workspace := filepath.Join(temp, "workspace")
	repository := filepath.Join(workspace, "app")
	ctMustMkdirAll(t, repository)
	store.TestGit(repository, []string{"init"})
	store.TestGit(repository, []string{"config", "user.email", "hel@example.test"})
	store.TestGit(repository, []string{"config", "user.name", "Hel Test"})
	ctMustWrite(t, filepath.Join(repository, "README.md"), []byte("hello"))
	store.TestGit(repository, []string{"add", "."})
	store.TestGit(repository, []string{"commit", "-m", "base"})
	store.TestGit(repository, []string{"remote", "add", "origin", "https://github.com/example/app.git"})
	base := store.TestGit(repository, []string{"rev-parse", "HEAD"})
	output := filepath.Join(workerRoot, "source.hel.zip")
	lastActivity := int64(1)
	title := "test"
	return checkpoint.CheckpointExportSpec{
		ProtocolVersion: checkpoint.CheckpointExportProtocolVersion,
		Session: core.SessionManifest{
			ID:              ctSession,
			Title:           "test",
			HarnessKind:     core.HarnessKindCodex,
			ProfileID:       "codex-1",
			NativeSessionID: ctNative,
			CreatedAt:       "2026-08-09T00:00:00Z",
			CheckpointedAt:  "2026-08-09T00:01:00Z",
			HelVersion:      "0.1.0",
			RelayVersion:    "0.1.0",
			AdapterVersion:  "test",
		},
		Target: core.TargetManifest{
			TemplateID: "local",
			TargetKind: "podman",
			Details:    map[string]string{},
		},
		Bundle: core.BundleManifest{
			ID:                "bundle",
			PrimaryRepository: "app",
		},
		RelayRoot:     workerRoot,
		HarnessHome:   harnessHome,
		WorkspaceRoot: workspace,
		Repositories: []checkpoint.CheckpointRepositorySpec{{
			ID:                  "app",
			RelativeDestination: "app",
			Capture:             checkpoint.CheckpointRepositoryCapture{Mode: checkpoint.CheckpointRepositoryCaptureDeltaFrom, BaseCommit: base},
		}},
		CanonicalSession: core.CanonicalSessionSnapshot{
			EventFrontier:       1,
			EventFrontierDigest: strings.Repeat("a", 64),
			Session: core.CanonicalSessionState{
				Execution:        core.CanonicalExecutionState{State: core.CanonicalExecutionStateIdle},
				LastActivityAtMs: &lastActivity,
				SessionTitle:     &title,
			},
			Transcript: []core.CanonicalTranscriptItem{{
				StableID:        "user-1",
				Position:        1,
				CreatedAtMs:     1,
				LastChangedAtMs: 1,
				Body: core.CanonicalTranscriptBodyUser{
					Content: []json.RawMessage{json.RawMessage(`{"type":"text","text":"hello"}`)},
				},
			}},
			QueuedPrompts: []core.CanonicalQueuedPrompt{{
				CommandID:  "queued-1",
				Kind:       core.CanonicalQueuedCommandKind{Kind: core.CanonicalQueuedCommandKindPrompt},
				Content:    []json.RawMessage{json.RawMessage(`{"type":"text","text":"next"}`)},
				QueuedAtMs: 2,
			}},
		},
		OutputPath: output,
	}, output
}

// ctCopyExecutor copies source to the last argument of every command.
func ctCopyExecutor(t *testing.T, source string) *ctExecutor {
	return &ctExecutor{execute: func(command *core.CommandSpec) (core.CommandOutput, error) {
		if len(command.Args) == 0 {
			return core.CommandOutput{}, errors.New("missing destination")
		}
		contents, err := os.ReadFile(source)
		if err != nil {
			return core.CommandOutput{}, err
		}
		if err := os.WriteFile(command.Args[len(command.Args)-1], contents, 0o644); err != nil {
			return core.CommandOutput{}, err
		}
		return core.CommandOutput{Status: 0, Stdout: []byte{}, Stderr: []byte{}}, nil
	}}
}

// ctSSHDockerExecutor answers the commands of a transfer over SSH from a
// container host and records them.
type ctSSHDockerExecutor struct {
	ctExecutor
	archive            []byte
	mu                 sync.Mutex
	commands           []core.CommandSpec
	failDownload       bool
	failStagingCleanup bool
}

func newCtSSHDockerExecutor(archive []byte) *ctSSHDockerExecutor {
	executor := &ctSSHDockerExecutor{archive: archive}
	executor.execute = executor.run
	return executor
}

func (e *ctSSHDockerExecutor) recorded() []core.CommandSpec {
	e.mu.Lock()
	defer e.mu.Unlock()
	return slices.Clone(e.commands)
}

func (e *ctSSHDockerExecutor) run(command *core.CommandSpec) (core.CommandOutput, error) {
	e.mu.Lock()
	e.commands = append(e.commands, command.Clone())
	e.mu.Unlock()
	remote := ""
	if len(command.Args) > 0 {
		remote = command.Args[len(command.Args)-1]
	}
	if command.Program == "scp" {
		if e.failDownload {
			return core.CommandOutput{Status: 23, Stdout: []byte{}, Stderr: []byte("scp unavailable")}, nil
		}
		if len(command.Args) == 0 {
			return core.CommandOutput{}, errors.New("missing local checkpoint path")
		}
		if err := os.WriteFile(command.Args[len(command.Args)-1], e.archive, 0o644); err != nil {
			return core.CommandOutput{}, err
		}
	}
	if command.Program == "ssh" && strings.Contains(remote, "'rm' '-f' '--' '.local/share/hel/transfers/") && e.failStagingCleanup {
		return core.CommandOutput{Status: 19, Stdout: []byte{}, Stderr: []byte("staging cleanup unavailable")}, nil
	}
	// The staging command reports the host's `$HOME` on stdout.
	stdout := []byte{}
	if command.Purpose == "stage remote container checkpoint" {
		stdout = []byte("MJ_REMOTE_HOME=/home/dev\n")
	}
	return core.CommandOutput{Status: 0, Stdout: stdout, Stderr: []byte{}}, nil
}

func ctPurposes(commands []core.CommandSpec) []string {
	purposes := make([]string, len(commands))
	for index := range commands {
		purposes[index] = commands[index].Purpose
	}
	return purposes
}

func ctHasPurpose(commands []core.CommandSpec, purpose string) bool {
	return slices.Contains(ctPurposes(commands), purpose)
}

func lastArg(command *core.CommandSpec) string {
	if len(command.Args) == 0 {
		return ""
	}
	return command.Args[len(command.Args)-1]
}

func TestExportAndTransferOnlyGateAfterLocalVerification(t *testing.T) {
	temp := t.TempDir()
	spec, source := ctFixture(t, temp)
	target, err := checkpoint.ExportCheckpoint(&spec)
	if err != nil {
		t.Fatal(err)
	}
	if target.EventFrontier != 1 {
		t.Fatalf("event frontier = %d", target.EventFrontier)
	}
	if target.EventFrontierDigest != spec.CanonicalSession.EventFrontierDigest {
		t.Fatalf("event frontier digest = %s", target.EventFrontierDigest)
	}
	destination := filepath.Join(temp, "controller/session.hel.zip")
	transfer := CheckpointTransfer{
		Locator:                     ctLocators(t)[0],
		SessionID:                   ctSession,
		OperationID:                 "test-transfer",
		RemoteArchive:               "/var/lib/hel/workers/source.hel.zip",
		Destination:                 destination,
		ExpectedSHA256:              target.Sha256,
		ExpectedEventFrontier:       1,
		ExpectedEventFrontierDigest: spec.CanonicalSession.EventFrontierDigest,
	}
	gate, err := transfer.Execute(ctCopyExecutor(t, source))
	if err != nil {
		t.Fatal(err)
	}
	if !gate.TeardownAllowed() {
		t.Fatal("teardown not allowed")
	}
	if gate.EventFrontier() != 1 {
		t.Fatalf("gate frontier = %d", gate.EventFrontier())
	}
	if gate.EventFrontierDigest() != spec.CanonicalSession.EventFrontierDigest {
		t.Fatalf("gate frontier digest = %s", gate.EventFrontierDigest())
	}
	verified, err := checkpoint.ReadArchiveVerified(destination)
	if err != nil {
		t.Fatal(err)
	}
	if verified.ArchiveSha256 != gate.SHA256() {
		t.Fatalf("archive digest = %s, gate digest = %s", verified.ArchiveSha256, gate.SHA256())
	}
}

// Windows runs no local bare sessions, as the Rust test's ignore says.
func TestLocalCheckpointTransferAndCleanupAcceptNativePaths(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("#1291: local bare fixture; a Windows controller runs no local bare sessions")
	}
	temp := t.TempDir()
	root := filepath.Join(temp, "Library/Application Support/mjolnir/instances/mac-checkpoint-1154/資料's $(literal)")
	spec, source := ctFixture(t, root)
	target, err := checkpoint.ExportCheckpoint(&spec)
	if err != nil {
		t.Fatal(err)
	}
	destination := filepath.Join(root, "controller/session.hel.zip")
	locator := &core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorLocalBare, WorkerRoot: spec.RelayRoot}
	transfer := CheckpointTransfer{
		Locator:                     locator,
		SessionID:                   ctSession,
		OperationID:                 "mac-checkpoint-1154",
		RemoteArchive:               source,
		Destination:                 destination,
		ExpectedSHA256:              target.Sha256,
		ExpectedEventFrontier:       1,
		ExpectedEventFrontierDigest: spec.CanonicalSession.EventFrontierDigest,
	}
	gate, err := transfer.Execute(core.ProcessExecutor{})
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(ctMustRead(t, destination), ctMustRead(t, source)) {
		t.Fatal("the installed archive differs from the source")
	}
	verified, err := checkpoint.ReadArchiveVerified(destination)
	if err != nil {
		t.Fatal(err)
	}
	if verified.ArchiveSha256 != target.Sha256 {
		t.Fatalf("archive digest = %s, want %s", verified.ArchiveSha256, target.Sha256)
	}
	plan, err := transfer.CleanupPlan(&gate)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := plan.Execute(core.ProcessExecutor{}); err != nil {
		t.Fatal(err)
	}
	if ctExists(source) {
		t.Fatal("the source archive survived its cleanup plan")
	}
	if !ctExists(destination) {
		t.Fatal("the installed archive is gone")
	}

	specPath := filepath.Join(root, "checkpoint spec.json")
	command, err := ExportCommand(locator, ctSession, specPath)
	if err != nil {
		t.Fatal(err)
	}
	if lastArg(&command) != specPath {
		t.Fatalf("export command ends with %q, want %q", lastArg(&command), specPath)
	}
	invalid := spec.RelayRoot + "/../source.hel.zip"
	_, err = TransferPlan(locator, ctSession, invalid, destination, "staging")
	if err == nil {
		t.Fatal("a path with a parent component was accepted")
	}
	if !strings.Contains(err.Error(), invalid) {
		t.Fatalf("error %q does not name %q", err, invalid)
	}
}

// Host-bare checkpoints stage to an ASCII path so ordinary SCP never checks quoted basenames.
func TestHostBareCheckpointPathsPreserveSpacesAndUnicodeOverSsh(t *testing.T) {
	locator := &core.TargetsTargetLocator{
		Kind:     core.TargetsTargetLocatorSshHostBare,
		SSH:      ctSSH(),
		DataRoot: "/source home/資料",
	}
	path := fmt.Sprintf("/source home/資料/workers/%s/quote's.zip", ctSession)
	staging := fmt.Sprintf(".local/share/hel/transfers/%s-operation.hel.zip", ctSession)
	temp := t.TempDir()
	destination := filepath.Join(temp, "destination")
	plan, err := TransferPlan(locator, ctSession, path, destination, staging)
	if err != nil {
		t.Fatal(err)
	}
	if len(plan.Commands) != 2 {
		t.Fatalf("plan has %d commands", len(plan.Commands))
	}
	if plan.Commands[0].Program != "ssh" {
		t.Fatalf("first program = %s", plan.Commands[0].Program)
	}
	stage := lastArg(&plan.Commands[0])
	if !strings.Contains(stage, core.PosixQuote(path)) {
		t.Fatalf("staging command %q does not quote the path", stage)
	}
	if !strings.Contains(stage, "ln -f --") || !strings.Contains(stage, "cp -f --") {
		t.Fatalf("staging command %q", stage)
	}
	scp := plan.Commands[1]
	if scp.Program != "scp" {
		t.Fatalf("second program = %s", scp.Program)
	}
	for _, arg := range scp.Args {
		if arg == "-O" || strings.Contains(arg, "'") {
			t.Fatalf("scp argument %q", arg)
		}
	}
	if !slices.ContainsFunc(scp.Args, func(arg string) bool { return strings.HasSuffix(arg, ":"+staging) }) {
		t.Fatalf("scp arguments %q do not end in the staging path", scp.Args)
	}
	executor := newCtSSHDockerExecutor(nil)
	if err := CleanupHostStaging(locator, staging, executor); err != nil {
		t.Fatal(err)
	}
	recorded := executor.recorded()
	if !strings.Contains(lastArg(&recorded[0]), fmt.Sprintf("'rm' '-f' '--' '%s'", staging)) {
		t.Fatalf("cleanup command %q", lastArg(&recorded[0]))
	}
	destination = filepath.Join(temp, "checkpoint.zip")
	transfer := CheckpointTransfer{
		Locator:                     locator,
		SessionID:                   ctSession,
		OperationID:                 "operation",
		RemoteArchive:               path,
		Destination:                 destination,
		ExpectedSHA256:              strings.Repeat("0", 64),
		ExpectedEventFrontier:       1,
		ExpectedEventFrontierDigest: strings.Repeat("a", 64),
	}
	hostStaging, ok, err := transfer.HostStagingPath()
	if err != nil || !ok || hostStaging != staging {
		t.Fatalf("host staging path = %q, %v, %v; want %q", hostStaging, ok, err, staging)
	}
	source := filepath.Join(temp, "source")
	ctMustWrite(t, source, []byte("archive bytes"))
	successful := transfer
	successful.ExpectedSHA256 = ctMustSHA256(t, source)
	executor = newCtSSHDockerExecutor([]byte("archive bytes"))
	if _, err := successful.Execute(executor); err != nil {
		t.Fatal(err)
	}
	if !ctHasPurpose(executor.recorded(), "remove remote checkpoint staging") {
		t.Fatal("a successful transfer did not remove its host staging")
	}
	for _, failDownload := range []bool{false, true} {
		executor := newCtSSHDockerExecutor([]byte("not the expected archive"))
		executor.failDownload = failDownload
		if _, err := successful.Execute(executor); err == nil {
			t.Fatalf("a transfer with a wrong archive succeeded (fail_download=%v)", failDownload)
		}
		if !ctHasPurpose(executor.recorded(), "remove remote checkpoint staging") {
			t.Fatalf("a failed transfer did not remove its host staging (fail_download=%v)", failDownload)
		}
	}
	executor = newCtSSHDockerExecutor([]byte{})
	executor.failDownload = true
	if _, _, err := successful.ExecuteRetainingHostStaging(executor); err == nil {
		t.Fatal("a retaining transfer with a failed download succeeded")
	}
	if !ctHasPurpose(executor.recorded(), "remove remote checkpoint staging") {
		t.Fatal("a failed retaining transfer did not remove its host staging")
	}
	for _, invalid := range []string{"/source/../bad", "/source/line\nbreak", "relative"} {
		if _, err := TransferPlan(locator, ctSession, invalid, "/tmp/destination", "safe-stage"); err == nil {
			t.Fatalf("transfer plan accepted %q", invalid)
		}
	}
}

func TestTransferRejectsATargetChecksumMismatch(t *testing.T) {
	temp := t.TempDir()
	spec, source := ctFixture(t, temp)
	if _, err := checkpoint.ExportCheckpoint(&spec); err != nil {
		t.Fatal(err)
	}
	destination := filepath.Join(temp, "controller/session.hel.zip")
	transfer := CheckpointTransfer{
		Locator:                     ctLocators(t)[0],
		SessionID:                   ctSession,
		OperationID:                 "test-transfer",
		RemoteArchive:               "/var/lib/hel/workers/source.hel.zip",
		Destination:                 destination,
		ExpectedSHA256:              strings.Repeat("b", 64),
		ExpectedEventFrontier:       1,
		ExpectedEventFrontierDigest: spec.CanonicalSession.EventFrontierDigest,
	}
	_, err := transfer.Execute(ctCopyExecutor(t, source))
	if err == nil {
		t.Fatal("a checksum mismatch was accepted")
	}
	if !strings.Contains(err.Error(), "checkpoint checksums differ") {
		t.Fatalf("error %q", err)
	}
	if ctExists(destination) {
		t.Fatal("the mismatched archive was installed")
	}
}

func TestSshDockerFailedHashCleansHostStagingButPreservesContainerArchive(t *testing.T) {
	temp := t.TempDir()
	destination := filepath.Join(temp, "controller/session.hel.zip")
	executor := newCtSSHDockerExecutor(bytes.Repeat([]byte{'x'}, 128*1024))
	transfer := CheckpointTransfer{
		Locator:                     ctSSHDockerLocator(t),
		SessionID:                   ctSession,
		OperationID:                 "test-transfer",
		RemoteArchive:               "/var/lib/hel/workers/source.hel.zip",
		Destination:                 destination,
		ExpectedSHA256:              strings.Repeat("0", 64),
		ExpectedEventFrontier:       1,
		ExpectedEventFrontierDigest: strings.Repeat("a", 64),
	}
	_, err := transfer.Execute(executor)
	if err == nil {
		t.Fatal("a failed hash was accepted")
	}
	if !strings.Contains(err.Error(), "checkpoint checksums differ") {
		t.Fatalf("error %q", err)
	}
	if ctExists(destination) {
		t.Fatal("the mismatched archive was installed")
	}
	commands := executor.recorded()
	if !slices.ContainsFunc(commands, func(command core.CommandSpec) bool {
		return command.Program == "ssh" && strings.Contains(lastArg(&command), "'rm' '-f' '--' '.local/share/hel/transfers/")
	}) {
		t.Fatal("host staging was not removed")
	}
	if slices.ContainsFunc(commands, func(command core.CommandSpec) bool {
		return strings.Contains(lastArg(&command), "'docker' 'exec'")
	}) {
		t.Fatal("the container archive was touched")
	}
}

func TestSshDockerDownloadAndStagingCleanupErrorsKeepTheOriginalFailure(t *testing.T) {
	temp := t.TempDir()
	destination := filepath.Join(temp, "controller/session.hel.zip")
	executor := newCtSSHDockerExecutor(bytes.Repeat([]byte{'x'}, 128*1024))
	executor.failDownload = true
	executor.failStagingCleanup = true
	transfer := CheckpointTransfer{
		Locator:                     ctSSHDockerLocator(t),
		SessionID:                   ctSession,
		OperationID:                 "test-transfer",
		RemoteArchive:               "/var/lib/hel/workers/source.hel.zip",
		Destination:                 destination,
		ExpectedSHA256:              strings.Repeat("0", 64),
		ExpectedEventFrontier:       1,
		ExpectedEventFrontierDigest: strings.Repeat("a", 64),
	}
	_, err := transfer.Execute(executor)
	if err == nil {
		t.Fatal("a failed download was accepted")
	}
	text := err.Error()
	if !strings.Contains(text, "download target checkpoint") {
		t.Fatal(text)
	}
	if !strings.Contains(text, "scp unavailable") {
		t.Fatal(text)
	}
	if !(strings.Contains(text, "clean target checkpoint host staging also failed") &&
		strings.Contains(text, "staging cleanup unavailable")) {
		t.Fatal(text)
	}
	commands := executor.recorded()
	if !slices.ContainsFunc(commands, func(command core.CommandSpec) bool {
		return command.Program == "ssh" && strings.Contains(lastArg(&command), "'rm' '-f' '--' '.local/share/hel/transfers/")
	}) {
		t.Fatal("host staging removal was not attempted")
	}
	if slices.ContainsFunc(commands, func(command core.CommandSpec) bool {
		return strings.Contains(lastArg(&command), "'docker' 'exec'")
	}) {
		t.Fatal("the container archive was touched")
	}
}

func TestOverlappingRemoteTransfersKeepTheirOwnBytesAndCleanup(t *testing.T) {
	type staging struct {
		mu           sync.Mutex
		changed      chan struct{}
		files        map[string][]byte
		copies       int
		firstCleaned bool
	}
	// notify wakes every waiter; callers hold mu.
	notify := func(state *staging) {
		close(state.changed)
		state.changed = make(chan struct{})
	}
	interleaved := func(state *staging, archive []byte, first bool) *ctExecutor {
		return &ctExecutor{execute: func(command *core.CommandSpec) (core.CommandOutput, error) {
			remote := lastArg(command)
			// Fixture paths contain no quotes or spaces. Inspect the final
			// remote argument, so a shared staging path really collides.
			remotePath := func() string {
				words := strings.Split(remote, " ")
				return strings.Trim(words[len(words)-1], "'")
			}
			switch command.Purpose {
			case "stage remote container checkpoint":
				state.mu.Lock()
				state.files[remotePath()] = slices.Clone(archive)
				state.copies++
				notify(state)
				state.mu.Unlock()
			case "download remote container checkpoint over SSH":
				deadline := time.NewTimer(5 * time.Second)
				defer deadline.Stop()
				state.mu.Lock()
				for state.copies < 2 || (!first && !state.firstCleaned) {
					changed := state.changed
					state.mu.Unlock()
					select {
					case <-changed:
					case <-deadline.C:
						return core.CommandOutput{}, errors.New("interleaved transfer stalled")
					}
					state.mu.Lock()
				}
				_, source, _ := strings.Cut(command.Args[len(command.Args)-2], ":")
				stored, present := state.files[source]
				state.mu.Unlock()
				if !present {
					return core.CommandOutput{}, errors.New("other transfer removed staging")
				}
				if err := os.WriteFile(remote, stored, 0o644); err != nil {
					return core.CommandOutput{}, err
				}
			case "remove remote checkpoint staging":
				state.mu.Lock()
				delete(state.files, remotePath())
				if first {
					state.firstCleaned = true
					notify(state)
				}
				state.mu.Unlock()
			default:
				return core.CommandOutput{}, fmt.Errorf("unexpected transfer command: %s", command.Purpose)
			}
			return core.CommandOutput{Status: 0, Stdout: []byte{}, Stderr: []byte{}}, nil
		}}
	}

	locators := ctLocators(t)
	for _, locator := range []*core.TargetsTargetLocator{locators[len(locators)-1], ctSSHDockerLocator(t)} {
		directory := t.TempDir()
		state := &staging{changed: make(chan struct{}), files: map[string][]byte{}}
		first := bytes.Repeat([]byte{'a'}, 192*1024)
		second := bytes.Repeat([]byte{'b'}, 256*1024)
		run := func(operation string, contents []byte, isFirst bool) error {
			source := filepath.Join(directory, operation+"-source.zip")
			if err := os.WriteFile(source, contents, 0o644); err != nil {
				return err
			}
			destination := filepath.Join(directory, operation+"-verified.zip")
			digest, err := checkpoint.CheckpointSha256(source)
			if err != nil {
				return err
			}
			transfer := CheckpointTransfer{
				Locator:                     locator,
				SessionID:                   ctSession,
				OperationID:                 operation,
				RemoteArchive:               "/workers/" + operation + ".zip",
				Destination:                 destination,
				ExpectedSHA256:              digest,
				ExpectedEventFrontier:       1,
				ExpectedEventFrontierDigest: strings.Repeat("a", 64),
			}
			gate, err := transfer.Execute(interleaved(state, contents, isFirst))
			if err != nil {
				return fmt.Errorf("%s: %w", operation, err)
			}
			installed, err := os.ReadFile(gate.ArchivePath())
			if err != nil {
				return err
			}
			if !bytes.Equal(installed, contents) {
				return fmt.Errorf("%s: installed archive differs from its own bytes", operation)
			}
			if gate.SHA256() != digest {
				return fmt.Errorf("%s: gate digest %s, want %s", operation, gate.SHA256(), digest)
			}
			return nil
		}
		results := make(chan error, 2)
		go func() { results <- run("first", first, true) }()
		go func() { results <- run("second", second, false) }()
		for range 2 {
			if err := <-results; err != nil {
				t.Fatal(err)
			}
		}
		state.mu.Lock()
		remaining := len(state.files)
		state.mu.Unlock()
		if remaining != 0 {
			t.Fatalf("%d staging files remain", remaining)
		}
	}
}

func TestCorruptOrTruncatedTransferPreservesPreviousCheckpointAndReportsEvidence(t *testing.T) {
	temp := t.TempDir()
	source := filepath.Join(temp, "source.zip")
	original := bytes.Repeat([]byte{'a'}, 192*1024)
	ctMustWrite(t, source, original)
	expectedSHA256 := ctMustSHA256(t, source)
	corrupt := slices.Clone(original)
	corrupt[80*1024] = 'b'
	for _, contents := range [][]byte{corrupt, slices.Clone(original[:1024])} {
		downloaded := filepath.Join(temp, "download.zip")
		ctMustWrite(t, downloaded, contents)
		actualSHA256 := ctMustSHA256(t, downloaded)
		destination := filepath.Join(temp, "previous.zip")
		ctMustWrite(t, destination, []byte("previous verified checkpoint"))
		transfer := CheckpointTransfer{
			Locator:                     ctSSHDockerLocator(t),
			SessionID:                   ctSession,
			OperationID:                 "failed-export",
			RemoteArchive:               "/workers/failed-export.zip",
			Destination:                 destination,
			ExpectedSHA256:              expectedSHA256,
			ExpectedEventFrontier:       1,
			ExpectedEventFrontierDigest: strings.Repeat("a", 64),
		}
		_, err := transfer.Execute(newCtSSHDockerExecutor(slices.Clone(contents)))
		if err == nil {
			t.Fatal("a corrupt transfer was accepted")
		}
		detail := err.Error()
		for _, expected := range []string{
			"complete checkpoint archive",
			ctSession,
			"failed-export",
			expectedSHA256,
			actualSHA256,
			fmt.Sprintf("downloaded_bytes=%d", len(contents)),
			"target archive retained at /workers/failed-export.zip",
			"retry a fresh export",
		} {
			if !strings.Contains(detail, expected) {
				t.Fatalf("missing %q from %s", expected, detail)
			}
		}
		if got := ctMustRead(t, destination); string(got) != "previous verified checkpoint" {
			t.Fatalf("previous checkpoint = %q", got)
		}
		if !bytes.Equal(ctMustRead(t, source), original) {
			t.Fatal("the source changed")
		}
	}
}

func TestRetainedHostStagingIsOneStagingCommandAndSurvivesOnlyUntilFailure(t *testing.T) {
	temp := t.TempDir()
	archive := bytes.Repeat([]byte{'z'}, 160*1024)
	source := filepath.Join(temp, "source.zip")
	ctMustWrite(t, source, archive)
	digest := ctMustSHA256(t, source)
	locator := ctSSHDockerLocator(t)
	frontierDigest := strings.Repeat("a", 64)
	transfer := func(destination string, expected string) *CheckpointTransfer {
		return &CheckpointTransfer{
			Locator:                     locator,
			SessionID:                   ctSession,
			OperationID:                 "retain-1",
			RemoteArchive:               "/var/lib/hel/workers/source.hel.zip",
			Destination:                 destination,
			ExpectedSHA256:              expected,
			ExpectedEventFrontier:       1,
			ExpectedEventFrontierDigest: frontierDigest,
		}
	}
	staging := fmt.Sprintf(".local/share/hel/transfers/%s-retain-1.hel.zip", ctSession)
	removals := func(executor *ctSSHDockerExecutor) int {
		count := 0
		for _, command := range executor.recorded() {
			if command.Program == "ssh" && strings.Contains(lastArg(&command), fmt.Sprintf("'rm' '-f' '--' '%s'", staging)) {
				count++
			}
		}
		return count
	}

	// Success keeps the staging file, reports `$HOME`, and needs exactly one
	// SSH session plus the download before verification.
	executor := newCtSSHDockerExecutor(slices.Clone(archive))
	destination := filepath.Join(temp, "controller/kept.hel.zip")
	verified, retained, err := transfer(destination, digest).ExecuteRetainingHostStaging(executor)
	if err != nil {
		t.Fatal(err)
	}
	if verified.SHA256() != digest {
		t.Fatalf("verified digest = %s, want %s", verified.SHA256(), digest)
	}
	if !bytes.Equal(ctMustRead(t, destination), archive) {
		t.Fatal("the installed archive differs from the downloaded one")
	}
	home := "/home/dev"
	if want := (&RetainedHostStaging{StagingPath: staging, RemoteHome: &home}); !reflect.DeepEqual(retained, want) {
		t.Fatalf("retained = %+v, want %+v", retained, want)
	}
	hostStaging, ok, err := transfer(destination, digest).HostStagingPath()
	if err != nil || !ok || hostStaging != staging {
		t.Fatalf("host staging path = %q, %v, %v; want %q", hostStaging, ok, err, staging)
	}
	commands := executor.recorded()
	wantPurposes := []string{"stage remote container checkpoint", "download remote container checkpoint over SSH"}
	if got := ctPurposes(commands); !reflect.DeepEqual(got, wantPurposes) {
		t.Fatalf("purposes = %q, want %q", got, wantPurposes)
	}
	stage := lastArg(&commands[0])
	if !strings.Contains(stage, "MJ_REMOTE_HOME=") || !strings.Contains(stage, "mkdir -p") {
		t.Fatal(stage)
	}

	// A checksum mismatch removes the retained file and leaves nothing behind.
	executor = newCtSSHDockerExecutor(slices.Clone(archive))
	rejected := filepath.Join(temp, "controller/rejected.hel.zip")
	_, _, err = transfer(rejected, strings.Repeat("0", 64)).ExecuteRetainingHostStaging(executor)
	if err == nil {
		t.Fatal("a checksum mismatch was accepted")
	}
	if !strings.Contains(err.Error(), "checkpoint checksums differ") {
		t.Fatal(err)
	}
	if HostStagingMayRemain(err) {
		t.Fatalf("staging reported as remaining: %v", err)
	}
	if ctExists(rejected) {
		t.Fatal("the rejected archive was installed")
	}
	if got := removals(executor); got != 1 {
		t.Fatalf("%d staging removals, want 1", got)
	}

	// When that removal fails too, the caller is told the file may remain.
	executor = newCtSSHDockerExecutor(slices.Clone(archive))
	executor.failStagingCleanup = true
	_, _, err = transfer(rejected, strings.Repeat("0", 64)).ExecuteRetainingHostStaging(executor)
	if err == nil {
		t.Fatal("a checksum mismatch was accepted")
	}
	if !HostStagingMayRemain(err) {
		t.Fatal(err)
	}
	if !strings.Contains(err.Error(), "checkpoint checksums differ") {
		t.Fatal(err)
	}

	// The ordinary entry point still removes staging before it returns.
	executor = newCtSSHDockerExecutor(slices.Clone(archive))
	plain := filepath.Join(temp, "controller/plain.hel.zip")
	if _, err := transfer(plain, digest).Execute(executor); err != nil {
		t.Fatal(err)
	}
	if got := removals(executor); got != 1 {
		t.Fatalf("%d staging removals, want 1", got)
	}
}

func TestStagingCommandRunsInARealShellAndReportsTheRemoteHome(t *testing.T) {
	temp := t.TempDir()
	home := filepath.Join(temp, "home")
	shims := filepath.Join(temp, "shims")
	ctMustMkdirAll(t, home)
	ctMustMkdirAll(t, shims)
	// A container engine whose `cp container:path destination` writes 128 KiB.
	engine := filepath.Join(shims, "docker")
	ctMustWrite(t, engine, []byte("#!/bin/sh\n[ \"$1\" = cp ] || exit 2\nhead -c 131072 /dev/zero > \"$3\"\n"))
	if err := os.Chmod(engine, 0o700); err != nil {
		t.Fatal(err)
	}
	staging, err := remoteStagingPath(ctSession, "real-shell")
	if err != nil {
		t.Fatal(err)
	}
	plan, err := TransferPlan(
		ctSSHDockerLocator(t),
		ctSession,
		"/var/lib/hel/workers/source.hel.zip",
		filepath.Join(temp, "local.zip"),
		staging,
	)
	if err != nil {
		t.Fatal(err)
	}
	if len(plan.Commands) != 2 {
		t.Fatalf("plan has %d commands", len(plan.Commands))
	}
	remote := lastArg(&plan.Commands[0])
	// The SSH host's login shell, played by a POSIX shell here (on Windows
	// Git's MSYS shell), which is handed its home and the shims as it spells
	// them. The remote line travels in the environment: the MSYS shell
	// parses its own command line and would mangle the line's quoting.
	shell, err := core.POSIXShell()
	if err != nil {
		t.Fatal(err)
	}
	shellHome, err := core.POSIXShellPath(home)
	if err != nil {
		t.Fatal(err)
	}
	shellShims, err := core.POSIXShellPath(shims)
	if err != nil {
		t.Fatal(err)
	}
	command := exec.Command(shell, "-c", `export PATH="$MJ_SHIMS:/usr/bin:/bin" && cd "$HOME" && eval "$MJ_REMOTE_LINE"`)
	command.Env = append(os.Environ(), "HOME="+shellHome, "MJ_SHIMS="+shellShims, "MJ_REMOTE_LINE="+remote)
	output, err := core.Capture(context.Background(), command)
	if err != nil {
		t.Fatal(err)
	}
	if !output.Status.Success() {
		t.Fatalf("staging command failed: %v: %s", output.Status, output.Stderr)
	}
	if got, want := string(output.Stdout), fmt.Sprintf("MJ_REMOTE_HOME=%s\n", shellHome); got != want {
		t.Fatalf("stdout = %q, want %q", got, want)
	}
	info, err := os.Stat(filepath.Join(home, staging))
	if err != nil {
		t.Fatal(err)
	}
	if info.Size() != 131072 {
		t.Fatalf("staged archive has %d bytes", info.Size())
	}
}

// POSIX spec commands request SSH gzip; Windows restore sends the spec
// directly. The path form of export sends no stdin.
func TestExportAndRestoreStreamTheirSpecGzippedOverSsh(t *testing.T) {
	for _, locator := range ctLocators(t) {
		export, err := ExportStdinCommand(locator, ctSession)
		if err != nil {
			t.Fatal(err)
		}
		restore, err := targets.OperationsFor(locator, nil).WorkerStdinCommand(ctSession, "hel", "restore-checkpoint", true)
		if err != nil {
			t.Fatal(err)
		}
		_, isWindows := targets.WindowsTargetOf(locator)
		if !export.SSHGzipStdin {
			t.Fatalf("%s export: %q", locator.Kind, export.Args)
		}
		wantRestoreGzip := !isWindows
		if restore.SSHGzipStdin != wantRestoreGzip {
			t.Fatalf("%s restore: gzip=%v args=%q", locator.Kind, restore.SSHGzipStdin, restore.Args)
		}
		for _, command := range []core.CommandSpec{export, restore} {
			if command.SSHGzipStdout {
				t.Fatalf("%s gzips stdout", locator.Kind)
			}
			if !slices.ContainsFunc(command.Args, func(arg string) bool { return strings.Contains(arg, "--spec") }) {
				t.Fatalf("%q", command.Args)
			}
		}
		pack, err := PackStdinCommand(locator, ctSession)
		if err != nil {
			t.Fatal(err)
		}
		if !pack.SSHGzipStdin {
			t.Fatalf("%s: %q", locator.Kind, pack.Args)
		}
		if pack.SSHGzipStdout {
			t.Fatalf("%s gzips stdout", locator.Kind)
		}
		path, err := ExportCommand(locator, ctSession, "/spec.json")
		if err != nil {
			t.Fatal(err)
		}
		if path.SSHGzipStdin {
			t.Fatalf("%s: the path form of export gzips stdin", locator.Kind)
		}
	}
}
