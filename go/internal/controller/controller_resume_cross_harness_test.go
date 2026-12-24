// Port of the tests of the cross-harness lanes, the native prior reads and the
// Move keep directory that live in
// mj-controller/src/controller/resume/tests.rs.

package controller

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

const claudePriorTranscript = `{"type":"user","message":{"content":"work"}}
{"type":"assistant","message":{"content":[{"type":"tool_use","id":"tool-a"}]}}
{"type":"user","message":{"content":[{"type":"tool_result","tool_use_id":"tool-a"}]}}
{"type":"system","subtype":"compact_boundary","timestamp":"2026-01-01T00:00:00Z"}
{"type":"user","isCompactSummary":true,"timestamp":"2026-01-01T00:00:01Z","message":{"content":"native prior state"}}
`

const antigravityPriorTranscript = `{"type":"USER_INPUT","status":"DONE","content":"work"}
{"type":"PLANNER_RESPONSE","status":"DONE","content":"answer","thinking":"hidden"}
{"type":"CHECKPOINT","status":"DONE","content":"native antigravity state"}
`

// antigravityPriorSnapshot is `antigravity_prior_snapshot`; the Claude one is
// resumeOriginClaudePriorSnapshot (`claude_prior_snapshot`).
func antigravityPriorSnapshot() core.CanonicalSessionSnapshot {
	snapshot := resumeOriginClaudePriorSnapshot()
	snapshot.Transcript[1].Body = core.CanonicalTranscriptBodyAgent{
		Chunks:    []json.RawMessage{json.RawMessage(`{"content":{"text":"answer","type":"text"}}`)},
		Streaming: false,
	}
	ordinal := uint64(2)
	snapshot.Transcript[1].LatestContentEventOrdinal = &ordinal
	return snapshot
}

func TestClaudePriorReadsLocalBareProfileHome(t *testing.T) {
	workerRoot := t.TempDir()
	project := filepath.Join(workerRoot, "profile/projects/-work")
	requireNoError(t, os.MkdirAll(project, 0o777))
	requireNoError(t, os.WriteFile(filepath.Join(project, "native-1.jsonl"), []byte(claudePriorTranscript), 0o666))
	target := core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorLocalBare, WorkerRoot: workerRoot}
	snapshot := resumeOriginClaudePriorSnapshot()

	prior, found, err := nativePriorFromTargetWhileCancellable(
		context.Background(),
		"session-1",
		&target,
		core.HarnessKindClaude,
		ctlStr("native-1"),
		&snapshot,
		core.ProcessExecutor{},
	)
	requireNoError(t, err)
	if !found {
		t.Fatal("local transcript should align with the canonical prefix")
	}
	if prior.Summary != "native prior state" {
		t.Fatalf("summary = %q, want %q", prior.Summary, "native prior state")
	}
	if prior.ThroughPosition != 1 {
		t.Fatalf("through position = %d, want 1", prior.ThroughPosition)
	}
}

func TestAntigravityPriorReadsLocalBareProfileHome(t *testing.T) {
	workerRoot := t.TempDir()
	logs := filepath.Join(workerRoot, "profile/antigravity-cli/brain/native-1/.system_generated/logs")
	requireNoError(t, os.MkdirAll(logs, 0o777))
	requireNoError(t, os.WriteFile(filepath.Join(logs, "transcript_full.jsonl"), []byte(antigravityPriorTranscript), 0o666))
	target := core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorLocalBare, WorkerRoot: workerRoot}
	snapshot := antigravityPriorSnapshot()

	prior, found, err := nativePriorFromTargetWhileCancellable(
		context.Background(),
		"session-1",
		&target,
		core.HarnessKindAntigravity,
		ctlStr("native-1"),
		&snapshot,
		core.ProcessExecutor{},
	)
	requireNoError(t, err)
	if !found {
		t.Fatal("local transcript should align with the canonical prefix")
	}
	if prior.Summary != "native antigravity state" {
		t.Fatalf("summary = %q, want %q", prior.Summary, "native antigravity state")
	}
	if prior.ThroughPosition != 1 {
		t.Fatalf("through position = %d, want 1", prior.ThroughPosition)
	}
}

type readOutcome int

const (
	readOutcomeTranscript readOutcome = iota
	readOutcomeMissing
	readOutcomeFailedStatus
	readOutcomeTransportError
	readOutcomeCancelled
)

// remoteTranscript is `RemoteTranscript` of the Rust test: the executor of a
// remote target that streams the transcript into the spool it is given.
type remoteTranscript struct {
	core.CommandExecutorDefaults
	t            *testing.T
	transcript   string
	scriptMarker string
	outcome      readOutcome
	started      bool
}

func (e *remoteTranscript) PauseDeadline() *core.DeadlinePause { return core.DeadlinePauseNone() }

func (e *remoteTranscript) CancellationRequestedWithoutDeadline() bool {
	return e.CancellationRequested()
}

func (e *remoteTranscript) ExecuteWithoutDeadline(command *core.CommandSpec) (core.CommandOutput, error) {
	return e.Execute(command)
}

func (e *remoteTranscript) ExecuteWithStdinWithoutDeadline(command *core.CommandSpec, input io.Reader) (core.CommandOutput, error) {
	return e.ExecuteWithStdin(command, input)
}

func (e *remoteTranscript) ExecuteCleanup(command *core.CommandSpec) (core.CommandOutput, error) {
	return e.Execute(command)
}

func (e *remoteTranscript) ExecuteCleanupWithTimeout(command *core.CommandSpec, _ time.Duration) (core.CommandOutput, error) {
	return e.ExecuteCleanup(command)
}

func (e *remoteTranscript) Execute(*core.CommandSpec) (core.CommandOutput, error) {
	panic("native transcript output must be streamed to the spool")
}

func (e *remoteTranscript) ExecuteToFile(command *core.CommandSpec, output *os.File) (core.CommandOutput, error) {
	t := e.t
	t.Helper()
	if e.started {
		t.Fatal("the transcript was read twice")
	}
	e.started = true
	if command.Program != "ssh" {
		t.Fatalf("program = %q, want ssh", command.Program)
	}
	if command.SSHSession == nil || command.SSHSession.Class != core.SshTrafficClassBulk {
		t.Fatalf("ssh session = %+v, want the bulk class", command.SSHSession)
	}
	remote := command.Args[len(command.Args)-1]
	for _, want := range []string{".local/share/hel/profiles/session-1", "native-1", e.scriptMarker} {
		if !strings.Contains(remote, want) {
			t.Fatalf("remote command %q does not contain %q", remote, want)
		}
	}
	var status int
	var stderr []byte
	switch e.outcome {
	case readOutcomeTranscript:
		_, err := output.WriteString(e.transcript)
		requireNoError(t, err)
	case readOutcomeMissing:
	case readOutcomeFailedStatus:
		// A failed command can leave a partial or even parseable spool.
		_, err := output.WriteString(e.transcript)
		requireNoError(t, err)
		status, stderr = 1, []byte("read failed")
	case readOutcomeTransportError:
		return core.CommandOutput{}, errors.New("connection refused")
	case readOutcomeCancelled:
		return core.CommandOutput{}, errors.New("transfer interrupted")
	}
	return core.CommandOutput{Status: status, Stdout: []byte{}, Stderr: stderr}, nil
}

func (e *remoteTranscript) CancellationRequested() bool {
	return e.started && e.outcome == readOutcomeCancelled
}

func TestNativePriorStreamsRemoteOutputAndDistinguishesFailureFromCancellation(t *testing.T) {
	if !resumeOriginTestsInChild(t, "MJ_NATIVE_PRIOR_REMOTE_TEST_CHILD") {
		return
	}
	target := core.TargetsTargetLocator{
		Kind:      core.TargetsTargetLocatorSshBare,
		SSH:       &core.SshTarget{Destination: "user@example.invalid", SSHArgs: []string{}},
		Workspace: ".local/share/hel/workspaces/session-1",
		WorkerID:  nil,
	}
	claude := resumeOriginClaudePriorSnapshot()
	antigravity := antigravityPriorSnapshot()
	for _, harness := range []struct {
		kind         core.HarnessKind
		transcript   string
		scriptMarker string
		canonical    *core.CanonicalSessionSnapshot
		summary      string
	}{
		{core.HarnessKindClaude, claudePriorTranscript, "/projects", &claude, "native prior state"},
		{core.HarnessKindAntigravity, antigravityPriorTranscript, "transcript_full.jsonl", &antigravity, "native antigravity state"},
	} {
		for _, outcome := range []readOutcome{
			readOutcomeTranscript,
			readOutcomeMissing,
			readOutcomeFailedStatus,
			readOutcomeTransportError,
			readOutcomeCancelled,
		} {
			executor := &remoteTranscript{
				t:            t,
				transcript:   harness.transcript,
				scriptMarker: harness.scriptMarker,
				outcome:      outcome,
			}
			prior, found, err := nativePriorFromTargetWhileCancellable(
				context.Background(),
				"session-1",
				&target,
				harness.kind,
				ctlStr("native-1"),
				harness.canonical,
				executor,
			)
			if !executor.started {
				t.Fatalf("%v outcome %d: the transcript was never read", harness.kind, outcome)
			}
			switch outcome {
			case readOutcomeTranscript:
				requireNoError(t, err)
				if !found {
					t.Fatal("streamed transcript should align")
				}
				if prior.Summary != harness.summary {
					t.Fatalf("summary = %q, want %q", prior.Summary, harness.summary)
				}
				if prior.ThroughPosition != 1 {
					t.Fatalf("through position = %d, want 1", prior.ThroughPosition)
				}
			case readOutcomeCancelled:
				if err == nil {
					t.Fatal("a cancelled read succeeded")
				}
				if !strings.Contains(err.Error(), "operation cancelled while reading native compaction") {
					t.Fatalf("error = %q", err)
				}
			default:
				requireNoError(t, err)
				if found {
					t.Fatalf("%v outcome %d: want no prior, got %+v", harness.kind, outcome, prior)
				}
			}
		}
	}
}

// receiveWithin is `recv_timeout`: nil when a value arrives within d.
func receiveWithin(channel <-chan struct{}, d time.Duration) error {
	select {
	case <-channel:
		return nil
	case <-time.After(d):
		return errors.New("timed out waiting on channel")
	}
}

func TestCrossHarnessLanesProveOverlapWithHandshakeChannels(t *testing.T) {
	provisionStarted := make(chan struct{}, 1)
	handoffStarted := make(chan struct{}, 1)
	provisionSeenHandoff := make(chan struct{}, 1)
	handoffSeenProvision := make(chan struct{}, 1)

	_, _, err := executeJoinedCrossHarnessWork(
		context.Background(),
		"provision",
		func(context.Context) (struct{}, error) {
			provisionStarted <- struct{}{}
			if err := receiveWithin(handoffStarted, 2*time.Second); err != nil {
				return struct{}{}, fmt.Errorf("wait for handoff start: %w", err)
			}
			provisionSeenHandoff <- struct{}{}
			return struct{}{}, nil
		},
		"handoff",
		func(context.Context) (struct{}, error) {
			handoffStarted <- struct{}{}
			if err := receiveWithin(provisionStarted, 2*time.Second); err != nil {
				return struct{}{}, fmt.Errorf("wait for provisioning start: %w", err)
			}
			handoffSeenProvision <- struct{}{}
			return struct{}{}, nil
		},
	)
	requireNoError(t, err)

	requireNoError(t, receiveWithin(provisionSeenHandoff, 2*time.Second))
	requireNoError(t, receiveWithin(handoffSeenProvision, 2*time.Second))
}

// Hard-won: 3af552f27: cross-harness provisioning ran without a Tokio reactor.
func TestCrossHarnessProvisioningLaneDrivesTokioIoAndTimers(t *testing.T) {
	_, _, err := executeJoinedCrossHarnessWork(
		context.Background(),
		"provision",
		func(ctx context.Context) (struct{}, error) {
			return blockOnCrossHarnessLane(ctx, "cross-harness provisioning", func(context.Context) (struct{}, error) {
				listener, err := net.Listen("tcp", "127.0.0.1:0")
				if err != nil {
					return struct{}{}, err
				}
				defer listener.Close()
				address := listener.Addr().String()
				var accepted, connected error
				var connection net.Conn
				var wait sync.WaitGroup
				wait.Add(2)
				go func() {
					defer wait.Done()
					var accept net.Conn
					accept, accepted = listener.Accept()
					if accepted == nil {
						accept.Close()
					}
				}()
				go func() {
					defer wait.Done()
					connection, connected = net.DialTimeout("tcp", address, 2*time.Second)
				}()
				wait.Wait()
				if accepted != nil {
					return struct{}{}, accepted
				}
				if connected != nil {
					return struct{}{}, connected
				}
				connection.Close()
				time.Sleep(time.Millisecond)
				return struct{}{}, nil
			})
		},
		"handoff",
		func(context.Context) (struct{}, error) { return struct{}{}, nil },
	)
	requireNoError(t, err)
}

// Hard-won: 7e50fc9fa: a cross-harness lane waited for its parent Move's worker permit.
func TestCrossHarnessLanesBorrowTheParentWorkerOwner(t *testing.T) {
	sessionID := "cross-harness-lane-owner-test"
	owner, err := store.WorkerTestPermit(context.Background(), sessionID, "test parent move")
	requireNoError(t, err)
	if owner == nil {
		t.Fatal("the gate refused the parent permit")
	}
	lane := func(name string) func(context.Context) (string, error) {
		return func(ctx context.Context) (string, error) {
			return blockOnCrossHarnessLane(ctx, name, func(ctx context.Context) (string, error) {
				nested, err := store.Require(ctx, sessionID)
				if err != nil {
					return "", err
				}
				return nested.OperationID(), nil
			})
		}
	}
	provisionOwner, handoffOwner, err := executeJoinedCrossHarnessWork(
		owner.ScopeBlocking(context.Background()),
		"provision",
		lane("provision"),
		"handoff",
		lane("handoff"),
	)
	requireNoError(t, err)
	if provisionOwner != owner.OperationID() {
		t.Fatalf("provision owner = %q, want %q", provisionOwner, owner.OperationID())
	}
	if handoffOwner != owner.OperationID() {
		t.Fatalf("handoff owner = %q, want %q", handoffOwner, owner.OperationID())
	}
	unrelated, err := store.WorkerTestPermit(context.Background(), sessionID, "test unrelated operation")
	requireNoError(t, err)
	if unrelated != nil {
		unrelated.Release()
		t.Fatal("an unrelated operation was admitted while the parent held the session")
	}
	owner.Release()
	next, err := store.WorkerTestPermit(context.Background(), sessionID, "test next operation")
	requireNoError(t, err)
	if next == nil {
		t.Fatal("the session stayed held after the parent permit was released")
	}
	next.Release()
}

func TestCrossHarnessLaneFailureCancelsAndJoinsThePeer(t *testing.T) {
	handoffStarted := make(chan struct{}, 1)
	handoffJoined := make(chan struct{}, 1)

	_, _, err := executeJoinedCrossHarnessWork(
		context.Background(),
		"provision",
		func(context.Context) (struct{}, error) {
			if err := receiveWithin(handoffStarted, 2*time.Second); err != nil {
				return struct{}{}, fmt.Errorf("wait for handoff start: %w", err)
			}
			return struct{}{}, errors.New("provisioning failed after handoff started")
		},
		"handoff",
		func(cancellation context.Context) (struct{}, error) {
			handoffStarted <- struct{}{}
			select {
			case <-cancellation.Done():
			case <-time.After(2 * time.Second):
				return struct{}{}, errors.New("peer was not cancelled: deadline has elapsed")
			}
			handoffJoined <- struct{}{}
			return struct{}{}, nil
		},
	)
	if err == nil {
		t.Fatal("the failed lane was not reported")
	}
	if err.Error() != "provisioning failed after handoff started" {
		t.Fatalf("error = %q", err)
	}
	requireNoError(t, receiveWithin(handoffJoined, 2*time.Second))
}

func TestCrossHarnessProvisionCancellationStopsTheNextCommand(t *testing.T) {
	var mu sync.Mutex
	var commands []string
	inner := &ctlTestExecutor{execute: func(command *core.CommandSpec) (core.CommandOutput, error) {
		mu.Lock()
		defer mu.Unlock()
		commands = append(commands, command.Purpose)
		return core.CommandOutput{Status: 0, Stdout: []byte{}, Stderr: []byte{}}, nil
	}}
	cancellation, cancel := context.WithCancel(context.Background())
	defer cancel()
	provision := &crossHarnessProvisionExecutor[*ctlTestExecutor]{
		inner:        inner,
		cancellation: cancellation,
	}
	command := laneCommand("provision target")
	_, err := provision.Execute(&command)
	requireNoError(t, err)
	cancel()

	_, err = provision.Execute(&command)
	if err == nil {
		t.Fatal("a command ran after the lane was cancelled")
	}
	if !strings.Contains(err.Error(), "cancelled while provisioning") {
		t.Fatalf("error = %q", err)
	}
	if !errors.Is(err, core.ErrOperationCancelled) {
		t.Fatalf("cancellation lost its identity: %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(commands) != 1 || commands[0] != "provision target" {
		t.Fatalf("commands = %q, want [provision target]", commands)
	}
}

func TestResolveMoveKeepDirMatchesWorkerStartupForSubdirsNestedReposAndPlainDirs(t *testing.T) {
	skipLocalBareOnWindows(t)
	temp := t.TempDir()
	repo := filepath.Join(temp, "repo")
	sub := filepath.Join(repo, "packages/app")
	nested := filepath.Join(repo, "vendor/nested")
	plain := filepath.Join(temp, "plain-dir")
	gone := filepath.Join(temp, "worktree/below")
	for _, directory := range []string{sub, nested, plain, gone} {
		requireNoError(t, os.MkdirAll(directory, 0o777))
	}
	requireNoError(t, os.WriteFile(filepath.Join(temp, "worktree/.git"), []byte("gitdir: "+filepath.Join(temp, "unmounted")+"\n"), 0o666))

	for _, directory := range []string{repo, nested} {
		command := exec.Command("git", "init", "-b", "main")
		command.Dir = directory
		if output, err := command.CombinedOutput(); err != nil {
			t.Fatalf("git init failed in %s: %v: %s", directory, err, output)
		}
	}

	sessionID := "move-keep-dir-resolve"
	backend := core.TargetsTargetLocator{
		Kind:       core.TargetsTargetLocatorLocalBare,
		WorkerRoot: filepath.Join(temp, "workers", sessionID),
	}

	for _, fixture := range []struct {
		label string
		cwd   string
	}{
		{"repo subdirectory", sub},
		{"nested repository", nested},
		{"plain directory", plain},
		{"worktree whose repository is gone", gone},
	} {
		environment := map[string]string{}
		startupKeep, err := core.InstallSessionKeepDir(fixture.cwd, sessionID, environment)
		requireNoError(t, err)
		moveKeep, err := resolveMoveKeepDir(core.ProcessExecutor{}, &backend, sessionID, fixture.cwd)
		requireNoError(t, err)
		canonical, err := core.EvalSymlinks(moveKeep)
		requireNoError(t, err)
		if canonical != startupKeep {
			t.Fatalf("Move keep dir must match worker startup MJ_KEEP_DIR for %s: %q != %q", fixture.label, canonical, startupKeep)
		}
	}
}
