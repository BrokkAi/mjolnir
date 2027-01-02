package controller

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/launchfence"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
	"github.com/BrokkAi/mjolnir/go/internal/worker"
	"github.com/BrokkAi/mjolnir/go/internal/workerstaging"
)

// A Claude session on a POSIX host moves in place to a custom Codex provider.
// Preparation ends the first pass after the hold, so the second pass holds a
// fence yet still owes the source's native summary for the handoff, as the
// first pass does: nothing has left the source before the reload commits. The
// catalog fetch runs on the target with the installed worker, after the
// handoff and never from the daemon.
func TestPosixInPlaceCatalogMoveReadsTheNativeSummaryBeforeTheFetchAfterPreparation(t *testing.T) {
	posixCatalogMove(t, posixYielded)
}

// The prepared worker is a private pin when the installed one is not current.
func TestPosixInPlaceCatalogMoveRunsThePrivatePinNotTheInstalledWorker(t *testing.T) {
	posixCatalogMove(t, posixYieldedPinned)
}

// A local bare session fetches through the helper too (#2751), so the daemon
// never makes the request from its own network.
func TestLocalBareInPlaceCatalogMoveRunsTheInstalledWorker(t *testing.T) {
	posixCatalogMove(t, posixLocalBare)
}

// A reload that started has left the source, so recovery reads no native
// summary from it. The typed phase and the legacy flag of an older worker both
// say so.
func TestPosixInPlaceCatalogMoveSkipsTheNativeSummaryOnceTheReloadStarted(t *testing.T) {
	posixCatalogMove(t, posixStartedTyped)
}

func TestPosixInPlaceCatalogMoveSkipsTheNativeSummaryForALegacyStartedHold(t *testing.T) {
	posixCatalogMove(t, posixStartedLegacy)
}

type posixCatalogScenario int

const (
	posixYielded posixCatalogScenario = iota
	posixYieldedPinned
	posixStartedTyped
	posixStartedLegacy
	posixLocalBare
	posixLocalBarePinned
)

func posixCatalogMove(t *testing.T, scenario posixCatalogScenario) {
	started := scenario == posixStartedTyped || scenario == posixStartedLegacy
	pinned := scenario == posixYieldedPinned || scenario == posixLocalBarePinned
	local := scenario == posixLocalBare || scenario == posixLocalBarePinned
	if !windowsRecoveryIsolated(t) {
		return
	}
	t.Chdir(t.TempDir())
	ctx := t.Context()
	c, _, backend, targetRoot := sshInPlaceMoveFixture(t, core.SshHostOsPosix)
	const id = core.LatchRelaySession
	var daemonRequests atomic.Int32
	c.Config.Profiles["codex"] = core.NewHarnessProfile(core.HarnessKindClaude, t.TempDir())
	c.Config.Profiles["other"] = customCatalogProfile(t, &daemonRequests)
	session := c.State.Sessions.IndexMut(id)
	session.HarnessKind = core.HarnessKindClaude
	if local {
		// The session runs on the daemon's own machine, under a worker root
		// the session owns.
		targetRoot = filepath.Join(t.TempDir(), id)
		requireNoError(t, os.MkdirAll(targetRoot, 0o700))
		c.Config.Targets["localhost"] = core.TargetTemplateLocalBare{}
		session.TargetTemplateID, session.TargetRuntime = "localhost", nil
		session.Target = core.TargetLocatorLocalBare{WorkerRoot: targetRoot}
		var err error
		backend, err = targets.BackendLocator(session.Target, session, &c.Config)
		requireNoError(t, err)
		if backend.Kind != core.TargetsTargetLocatorLocalBare {
			t.Fatalf("backend = %v", backend.Kind)
		}
	}
	requireNoError(t, store.SaveSession(session))
	projection := core.MaterializedSessionEmpty(id)
	requireNoError(t, store.SaveMaterializedSession(&projection))
	op := InPlaceOperation(&c, "other")
	op.Phase = core.MovePhaseCapturing
	op.AcknowledgeInterruption = true
	workerRoot := filepath.Join(t.TempDir(), id)
	t.Cleanup(func() { sessionruntime.WaitForRelayProxiesForTest(t) })
	requireNoError(t, os.MkdirAll(workerRoot, 0700))
	root := worker.SeedSourceRelay(workerRoot)
	if started {
		// The interrupted daemon's worker already started the destination.
		if scenario == posixStartedLegacy {
			worker.SeedLegacyRestartedHold(root, op.OperationID)
		} else {
			worker.SeedInPlaceHold(root, op.OperationID, true)
		}
		snapshot := tcRelaySnapshot(t, root)
		operational := snapshot.OperationalState()
		hold := operational.InPlaceMoveHold
		typed := hold != nil && hold.ReloadPhase != nil && hold.ReloadPhase.Phase == core.InPlaceReloadPhaseStarted
		if hold == nil || !hold.HarnessRestarted || typed != (scenario == posixStartedTyped) {
			t.Fatalf("seeded hold = %+v", hold)
		}
		op.InPlaceState.FenceDispatch(*operational.StoreID)
	}
	requireNoError(t, store.SaveMoveOperation(&op))

	// The two commands the handoff and the fetch are ordered by, and the
	// read of the committed launch that follows the handoff.
	const nativeRead = "read source native transcript for compaction"
	const catalogFetch = "fetch Codex model catalog"
	var purposes []string
	var fetch *core.CommandSpec
	var readLaunch bool
	executor := &checkpointTestsExecutor{execute: func(cmd *core.CommandSpec) (core.CommandOutput, error) {
		switch cmd.Purpose {
		case "read worker launch state":
			readLaunch = true
		case nativeRead:
			purposes = append(purposes, cmd.Purpose)
		case catalogFetch:
			purposes = append(purposes, cmd.Purpose)
			fetch = cmd
			return core.CommandOutput{}, errors.New("the test stops at the catalog fetch")
		}
		return core.CommandOutput{}, nil
	}}
	admission := store.SessionAdmission(id)
	defer admission.Release()
	var err error
	if !started {
		channels := StartSourceRelayManager(ctx, root)
		request := errors.New("prepare target helper")
		err = c.ExecuteMove(ctx, &admission, &op, nil, executor, &channels.Control, MoveSourceRelay{}, LifecycleWorker{Request: request})
		requireNoError(t, channels.Shutdown.Shutdown(ctx))
		sessionruntime.WaitForRelayProxiesForTest(t)
		if !errors.Is(err, request) || len(purposes) != 0 {
			t.Fatalf("first pass: %v commands=%q", err, purposes)
		}
	}
	channels := StartSourceRelayManager(ctx, root)
	// With a matching digest no private pin was staged.
	prepared := &PreparedWorker{Backend: backend}
	wantExecutable := targetRoot + "/hel"
	if local {
		// This machine spells its own worker path.
		wantExecutable = launchfence.InstalledWorker(&backend, targetRoot)
	}
	if pinned {
		helper := filepath.Join(t.TempDir(), "hel")
		requireNoError(t, os.WriteFile(helper, []byte(core.WorkerBuildStamp()), 0o600))
		pin, err := workerstaging.StageWorkerBinaryForUpgrade(executor, &backend, id, workerstaging.WorkerInstallHost{Path: helper})
		requireNoError(t, err)
		defer pin.Close()
		prepared.Candidate = pin
		wantExecutable = targetRoot + "/" + pin.Name()
		if local {
			wantExecutable, err = pin.Executable()
			requireNoError(t, err)
		}
	}
	outcome, err := c.RecoverMoveManagedControlled(ctx, &admission, tcLoadMove(t), executor, &channels.Control,
		LifecycleWorker{Prepared: prepared})
	requireNoError(t, channels.Shutdown.Shutdown(ctx))
	sessionruntime.WaitForRelayProxiesForTest(t)
	if started {
		// The handoff is prepared before the committed launch is read, and
		// the reload that started has nothing left to read from the source.
		if err != nil || outcome.Outcome != "interrupted" || !readLaunch || len(purposes) != 0 {
			t.Fatalf("started reload: %+v %v commands=%q", outcome, err, purposes)
		}
		return
	}
	if err != nil || outcome.Outcome != "failed" || fetch == nil {
		t.Fatalf("second pass: %+v %v commands=%q", outcome, err, purposes)
	}
	want := launchfence.Command(&backend, wantExecutable, "fetch-codex-catalog")
	wantPurposes := []string{nativeRead, catalogFetch}
	if local {
		// The daemon reads a local source's transcript itself.
		wantPurposes = []string{catalogFetch}
	}
	if !slices.Equal(purposes, wantPurposes) || fetch.Program != want.Program || !slices.Equal(fetch.Args, want.Args) {
		t.Fatalf("commands = %q, want %q; fetch ran %v", purposes, wantPurposes, fetch.Args)
	}
	input, _ := fetch.SensitiveStdin()
	snapshot := tcRelaySnapshot(t, root)
	if !strings.Contains(string(input), catalogTestKey) || daemonRequests.Load() != 0 || tcLoadSession(t).LastProfile != "codex" ||
		snapshot.OperationalState().InPlaceMoveHold != nil {
		t.Fatalf("request reached the helper: %v, daemon requests=%d", strings.Contains(string(input), catalogTestKey), daemonRequests.Load())
	}
}
