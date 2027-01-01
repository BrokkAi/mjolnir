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
	"github.com/BrokkAi/mjolnir/go/internal/worker"
	"github.com/BrokkAi/mjolnir/go/internal/workerstaging"
)

// A Claude session on a POSIX host moves in place to a custom Codex provider.
// Preparation ends the first pass after the hold, so the second pass holds a
// fence yet still owes the source's native summary for the handoff. Only a
// Move the daemon recovered skips it. Either way the catalog fetch runs on the
// target with the installed worker, after the handoff and never from the
// daemon.
func TestPosixInPlaceCatalogMoveKeepsTheNativeHandoffAcrossPreparation(t *testing.T) {
	posixCatalogMove(t, true, false)
}

func TestPosixInPlaceCatalogMoveRecoveredAfterPreparationSkipsTheNativeHandoff(t *testing.T) {
	posixCatalogMove(t, false, false)
}

// The prepared worker is a private pin when the installed one is not current.
func TestPosixInPlaceCatalogMoveRunsThePrivatePinNotTheInstalledWorker(t *testing.T) {
	posixCatalogMove(t, true, true)
}

func posixCatalogMove(t *testing.T, fresh, pinned bool) {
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
	requireNoError(t, store.SaveMoveOperation(&op))

	// Only the two commands the handoff and the fetch are ordered by.
	const nativeRead = "read source native transcript for compaction"
	const catalogFetch = "fetch Codex model catalog"
	var purposes []string
	var fetch *core.CommandSpec
	executor := &checkpointTestsExecutor{execute: func(cmd *core.CommandSpec) (core.CommandOutput, error) {
		switch cmd.Purpose {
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
	channels := StartSourceRelayManager(ctx, root)
	request := errors.New("prepare target helper")
	err := c.ExecuteMove(ctx, &admission, &op, nil, executor, &channels.Control, MoveSourceRelay{}, LifecycleWorker{Request: request})
	requireNoError(t, channels.Shutdown.Shutdown(ctx))
	sessionruntime.WaitForRelayProxiesForTest(t)
	if !errors.Is(err, request) || len(purposes) != 0 {
		t.Fatalf("first pass: %v commands=%q", err, purposes)
	}
	channels = StartSourceRelayManager(ctx, root)
	// With a matching digest no private pin was staged.
	prepared := &PreparedWorker{Backend: backend}
	wantExecutable := targetRoot + "/hel"
	if pinned {
		helper := filepath.Join(t.TempDir(), "hel")
		requireNoError(t, os.WriteFile(helper, []byte(core.WorkerBuildStamp()), 0o600))
		pin, err := workerstaging.StageWorkerBinaryForUpgrade(executor, &backend, id, workerstaging.WorkerInstallHost{Path: helper})
		requireNoError(t, err)
		defer pin.Close()
		prepared.Candidate = pin
		wantExecutable = targetRoot + "/" + pin.Name()
	}
	outcome, err := c.RecoverMoveManagedControlled(ctx, &admission, tcLoadMove(t), executor, &channels.Control,
		LifecycleWorker{Prepared: prepared, FreshMove: fresh})
	requireNoError(t, channels.Shutdown.Shutdown(ctx))
	sessionruntime.WaitForRelayProxiesForTest(t)
	if err != nil || outcome.Outcome != "failed" || fetch == nil {
		t.Fatalf("second pass: %+v %v commands=%q", outcome, err, purposes)
	}
	want := launchfence.Command(&backend, wantExecutable, "fetch-codex-catalog")
	wantPurposes := []string{catalogFetch}
	if fresh {
		wantPurposes = []string{nativeRead, catalogFetch}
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
