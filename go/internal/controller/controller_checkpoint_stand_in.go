// Port of mj-controller/src/controller/checkpoint/stand_in.rs.

// The parent half of the stand-in latch relay: a relay target that runs this
// test binary again as the relay (`mj_worker::stand_in_relay`), and the
// controller fixtures built on it. mj-daemon's tests use these through the
// `test-support` feature.

package controller

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/BrokkAi/acp-go/jsonvalue"

	"github.com/BrokkAi/mjolnir/go/internal/checkpoint"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
	"github.com/BrokkAi/mjolnir/go/internal/sessiontypes"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

// LatchRelayChildTest is the Go test the stand-in child runs; it calls the
// worker's ServeLatchRelay. It is the Go name of the Rust test
// `stand_in_relay::latch_relay_child_serves_stdio`, and every test binary
// that starts a latch relay defines it (see lib_test.go).
const LatchRelayChildTest = "TestLatchRelayChildServesStdio"

// Whether the scripted relay understands the early checkpoint release.
// Rust: #[cfg(unix)]
type ReleaseSupport int

const (
	ReleaseSupportSupported ReleaseSupport = iota
	// Answer a release exactly as a worker that predates the command does:
	// its `RelayCommand` cannot deserialize the variant at all.
	ReleaseSupportRejected
)

// Metadata reported at the cut by this stand-in's current resumed relay.
// Rust: #[cfg(unix)]
func CurrentLatchArchiveMetadata(input *checkpoint.ArchiveInput) {
	canonical := &input.CanonicalSession
	if len(canonical.AssessmentState) == 0 {
		panic("fixture assessment")
	}
	state, err := jsonvalue.Parse(canonical.AssessmentState)
	if err != nil {
		panic(fmt.Sprintf("valid fixture assessment: %v", err))
	}
	assessment, err := core.CheckpointDecode(state)
	if err != nil {
		panic(fmt.Sprintf("valid fixture assessment: %v", err))
	}
	assessment.OpenRequest = &core.CheckpointOpenRequest{Request: nil, PersonInputThrough: 0}
	encoded, err := core.SerdeJSON(assessment)
	if err != nil {
		panic(err)
	}
	canonical.AssessmentState = encoded
	canonical.NotificationStack = &core.NotificationStack{}
	openedOrdinal := uint64(1)
	canonical.NativeUseEvidence = &core.NativeSessionUseEvidence{
		Version:         1,
		NativeSessionID: "native-session",
		OpenedOrdinal:   &openedOrdinal,
		Usage:           core.NativeSessionUseUsed,
	}
}

// The shell command a stand-in `hel` runs for `worker proxy`: one more
// connection to the stand-in relay over `relay_root`. A checkpoint opens such
// a connection for its project-memory transaction from the worker root, not
// from the session manager's target, so a fixture whose session has project
// memory needs its `hel` to answer it.
// Rust: #[cfg(unix)]
func LatchRelayProxyCommand(relayRoot string) string {
	quote := func(path string) string {
		return "'" + strings.ReplaceAll(path, "'", `'\''`) + "'"
	}
	binary, err := os.Executable()
	if err != nil {
		panic(fmt.Sprintf("locate the test binary: %v", err))
	}
	return fmt.Sprintf(
		"%s=%s %s -test.run %s -test.v | grep --line-buffered '^{'",
		core.LatchRelayRoot, quote(relayRoot), quote(binary), quote("^"+LatchRelayChildTest+"$"),
	)
}

// A relay target served by this test binary over stdio. Each start of the
// server appends to `starts`, if given.
// Rust: #[cfg(unix)]
func LatchRelayTarget(relayRoot string, starts *string, release ReleaseSupport, running bool) sessiontypes.RelaySessionTarget {
	// `RelayClient` parses every stdout line as JSON, so the test framework's
	// own progress lines are dropped before they reach the protocol reader.
	script := fmt.Sprintf("\"$0\" -test.run '^%s$' -test.v | grep --line-buffered '^{'", LatchRelayChildTest)
	executable, err := os.Executable()
	if err != nil {
		panic(fmt.Sprintf("locate the test binary: %v", err))
	}
	// A POSIX shell with grep: on Windows Git's, which PATH may not name.
	shell, err := core.POSIXShell()
	if err != nil {
		panic(fmt.Sprintf("find a POSIX shell for the latch relay: %v", err))
	}
	spec := core.NewCommandSpec(shell, []string{"-c", script, executable}).WithPurpose("test latch relay")
	spec.Env[core.LatchRelayRoot] = relayRoot
	if starts != nil {
		spec.Env[core.LatchRelayStarts] = *starts
	}
	if _, set := os.LookupEnv(core.LatchCheckpointOnly); set {
		spec.Env[core.LatchCheckpointOnly] = "1"
	}
	for _, key := range []string{
		"MJ_TEST_QUOTA_BARRIER_RACE",
		"MJ_TEST_CUT_QUIESCE_HOOK",
		"MJ_TEST_CUT_QUIESCE_MODE",
		"MJ_TEST_MOVE_RECOVERY_WIRE_ROOT",
		"MJ_TEST_MOVE_RECOVERY_MODE",
		core.LatchRelayMaxProtocol,
		core.LatchRejectProjectMemory,
		core.LatchRecordSubagentAdmission,
		core.LatchDropAdmissionCloseReply,
	} {
		if value, set := os.LookupEnv(key); set {
			spec.Env[key] = value
		}
	}
	if release == ReleaseSupportRejected {
		spec.Env[core.LatchRelayRejectRelease] = "1"
	}
	if running {
		spec.Env[core.LatchRelayRunning] = "1"
	}
	return sessiontypes.RelaySessionTarget{
		SessionID:      core.LatchRelaySession,
		Spec:           spec,
		WorkerRecovery: nil,
		ProjectMemory:  nil,
	}
}

// The session actor absorbs a returned connection on its own task, so the
// first command after a latch ends may still be refused.
// Rust: #[cfg(unix)]
func WaitUntilTheActorServesAgain(ctx context.Context, handle *sessionruntime.ManagedSessionHandle) {
	for attempt := 0; ; attempt++ {
		if handle.SyncNow(ctx) == nil {
			return
		}
		if attempt >= 200 {
			panic("the actor never took its connection back")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

type fixtureCleanup interface {
	Cleanup(func())
	Errorf(string, ...any)
}

// A live session behind the scripted relay, in `state`, whose installed
// archive holds exactly what that relay journals at startup, so a close
// reuses the archive and nothing but the scripted write moves the cut.
// Rust: #[cfg(unix)]
func CloseCutController(t fixtureCleanup, ctx context.Context, state core.SessionState) (Controller, *sessionruntime.SessionManagerChannels, *sessionruntime.ManagedSessionHandle) {
	return CloseCutControllerWith(t, ctx, state, false)
}

// [`close_cut_controller`], with the stand-in worker holding a running turn
// when `running`.
// Rust: #[cfg(unix)]
func CloseCutControllerWith(t fixtureCleanup, ctx context.Context, state core.SessionState, running bool) (Controller, *sessionruntime.SessionManagerChannels, *sessionruntime.ManagedSessionHandle) {
	return CloseCutControllerForChild(t, ctx, state, running, nil)
}

// Rust: #[cfg(unix)]
func CloseCutControllerForChild(t fixtureCleanup, ctx context.Context, state core.SessionState, running bool, relation *core.SubagentRecord) (Controller, *sessionruntime.SessionManagerChannels, *sessionruntime.ManagedSessionHandle) {
	return closeCutController(t, ctx, state, running, relation, nil)
}

// CloseCutControllerPlaced is CloseCutControllerWith with the session placed
// by place, which may also add the target template it names to the
// configuration, before the session is first saved. The default placement is
// a local bare worker root in its POSIX form, which a Windows controller's
// tests place elsewhere (#1291).
func CloseCutControllerPlaced(t fixtureCleanup, ctx context.Context, state core.SessionState, running bool, place func(*core.SessionRecord, *core.Config)) (Controller, *sessionruntime.SessionManagerChannels, *sessionruntime.ManagedSessionHandle) {
	return closeCutController(t, ctx, state, running, nil, place)
}

func closeCutController(t fixtureCleanup, ctx context.Context, state core.SessionState, running bool, relation *core.SubagentRecord, place func(*core.SessionRecord, *core.Config)) (Controller, *sessionruntime.SessionManagerChannels, *sessionruntime.ManagedSessionHandle) {
	// The Rust fixture exits the process when a suspend hangs. A Go test
	// binary runs many tests, so the watchdog also stops with the test's
	// context.
	go func() {
		select {
		case <-ctx.Done():
		case <-time.After(120 * time.Second):
			fmt.Fprintln(os.Stderr, "the suspend never finished")
			os.Exit(101)
		}
	}()
	dataDirectory, set := os.LookupEnv("MJ_DATA_DIR")
	if !set {
		panic("MJ_DATA_DIR is not set")
	}
	relayRoot := filepath.Join(dataDirectory, "relay")
	profileHome := filepath.Join(dataDirectory, "profile")
	archiveDirectory := filepath.Join(dataDirectory, "archives")
	for _, directory := range []string{relayRoot, profileHome, archiveDirectory} {
		if err := os.MkdirAll(directory, 0o777); err != nil {
			panic(err)
		}
	}
	input := CheckpointArchiveInput(core.LatchRelaySession, 2, nil, nil)
	var goal core.GoalState
	if err := json.Unmarshal([]byte(`{"known":true,"execution":{"version":1,"status":"idle"}}`), &goal); err != nil {
		panic(err)
	}
	input.CanonicalSession.Session.Configuration.Goal = &goal
	if version, err := strconv.ParseUint(os.Getenv(core.LatchRelayMaxProtocol), 10, 32); err == nil &&
		uint32(version) >= core.RelayCheckpointPromptContextProtocol {
		CurrentLatchArchiveMetadata(&input)
	}
	checkpointArg := WriteCheckpointArchiveInput(archiveDirectory, core.LatchRelaySession, input)

	config := core.DefaultConfig()
	config.Profiles["codex"] = core.NewHarnessProfile(core.HarnessKindCodex, profileHome)
	repositoryGithub := "example/project"
	config.ReplaceBundle("project", core.ProjectBundle{
		PrimaryRepo: "project",
		Repositories: []core.ProjectRepository{{
			ID:           "project",
			Github:       &repositoryGithub,
			Local:        nil,
			Destination:  "project",
			GitRef:       nil,
			MbxNamespace: nil,
		}},
	})
	session := store.CheckpointTestSession(core.LatchRelaySession)
	session.State = state
	session.TargetTemplateID = "removed-local"
	runtime := core.TargetRuntimeSettingsFromTemplate(core.TargetTemplateLocalBare{})
	session.TargetRuntime = &runtime
	session.Target = core.TargetLocatorLocalBare{WorkerRoot: filepath.Join(dataDirectory, "workers", core.LatchRelaySession)}
	session.Checkpoint = &checkpointArg
	if place != nil {
		place(&session, &config)
	}
	if relation != nil {
		if err := store.SaveSubagentSession(&session, relation); err != nil {
			panic(err)
		}
	} else if err := store.SaveSession(&session); err != nil {
		panic(err)
	}

	loaded, err := store.LoadState()
	if err != nil {
		panic(err)
	}
	controller := Controller{Config: config, State: loaded}

	channels, err := sessionruntime.SpawnSessionManager(ctx)
	if err != nil {
		panic(err)
	}
	t.Cleanup(func() {
		cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 60*time.Second)
		defer cancel()
		if err := channels.Shutdown.Shutdown(cleanupCtx); err != nil {
			t.Errorf("shut down session manager: %v", err)
		}
		if err := sessionruntime.RelayProxiesEndedForTest(cleanupCtx); err != nil {
			t.Errorf("wait for relay processes: %v", err)
		}
	})
	if err := channels.Targets.Send([]sessiontypes.RelaySessionTarget{
		LatchRelayTarget(relayRoot, nil, ReleaseSupportSupported, running),
	}); err != nil {
		panic(err)
	}
	handle, err := channels.Control.WaitForSession(ctx, core.LatchRelaySession, 10*time.Second)
	if err != nil {
		panic(err)
	}
	return controller, channels, handle
}
