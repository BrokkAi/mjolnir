package workerstaging

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/sessiontypes"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
)

func TestWindowsStaleWorkerPreparationUploadsBeforePermitAndPromotionDoesNot(t *testing.T) {
	const isolated = "MJ_TEST_WINDOWS_WAKE_STAGE_ORDER"
	if os.Getenv(isolated) == "" {
		targets.NewIsolatedTest(targets.TestName("workerstaging::tests", t.Name())).Env(isolated, "1").IsolatedStore(t.TempDir()).Run(t)
		return
	}
	const id = "0123456789abcdef0123456789abcdef"
	source := filepath.Join(t.TempDir(), "hel.exe")
	data := append([]byte(core.WorkerBuildStamp()), bytes.Repeat([]byte("worker payload"), 10000)...)
	if err := os.WriteFile(source, data, 0600); err != nil {
		t.Fatal(err)
	}
	locator := core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorSshBare, Workspace: `workspaces\` + id, SSH: &core.SshTarget{Destination: "win.test", Os: core.SshHostOsWindows}}
	held := false
	missingRoot := false
	uploads, promotions := 0, 0
	executor := &workerTestExecutor{}
	executor.execute = func(command *core.CommandSpec) (core.CommandOutput, error) {
		switch command.Purpose {
		case "detect target platform":
			return core.CommandOutput{Stdout: []byte("AMD64\n")}, nil
		case "identify installed Mjolnir worker binary":
			if missingRoot {
				return core.CommandOutput{Status: 1}, nil
			}
			return core.CommandOutput{Stdout: []byte(strings.Repeat("0", 64))}, nil
		case "verify shared Mjolnir worker":
			return core.CommandOutput{Status: 1, Stdout: []byte("hel-run-missing\r\n")}, nil
		case "publish and link Mjolnir worker":
			if missingRoot && strings.Contains(strings.Join(command.Args, " "), "--require-root") {
				return core.CommandOutput{}, errors.New("worker root does not exist")
			}
		case "install the prepared Mjolnir worker":
			if !held {
				return core.CommandOutput{}, errors.New("promotion without permit")
			}
			promotions++
		}
		return core.CommandOutput{}, nil
	}
	executor.executeWithStdin = func(command *core.CommandSpec, input io.Reader) (core.CommandOutput, error) {
		if command.Purpose != "stage replacement Mjolnir worker" {
			return core.CommandOutput{}, errors.New("unexpected streamed command")
		}
		if held {
			return core.CommandOutput{}, errors.New("upload under worker permit")
		}
		payload, err := io.ReadAll(input)
		if err != nil {
			return core.CommandOutput{}, err
		}
		if len(payload) == 0 {
			return core.CommandOutput{}, errors.New("empty upload")
		}
		uploads++
		return core.CommandOutput{}, nil
	}
	plan, err := WorkerBinaryRefreshPlan(&locator, id)
	if err != nil {
		t.Fatal(err)
	}
	deferred := plan.(sessiontypes.WorkerBinaryRefreshDeferred)
	digest, err := core.WorkerExecutableDigest(source)
	if err != nil {
		t.Fatal(err)
	}
	candidate, err := PrepareRecoveryWorkerBinaryWithSource(executor, &deferred.Refresh, RecoveryWorkerSource{Path: source, Digest: digest})
	if candidate != nil {
		defer candidate.Close()
	}
	if err != nil || candidate == nil {
		t.Fatalf("prepare stale worker: %v", err)
	}
	permit, err := store.WorkerTestPermit(context.Background(), id, "wake")
	if err != nil || permit == nil {
		t.Fatalf("worker permit: %v", err)
	}
	defer permit.Release()
	held = true
	if err := candidate.InstallWithExecutor(permit, executor); err != nil {
		t.Fatal(err)
	}
	if uploads != 1 || promotions != 1 {
		t.Fatalf("uploads=%d promotions=%d", uploads, promotions)
	}

	// Unlike a wake, Resume may be reconstructing the worker root.
	permit.Release()
	held = false
	missingRoot = true
	cache := t.TempDir()
	pin := filepath.Join(cache, digest, pinnedWorkerFileName())
	if err := os.MkdirAll(filepath.Dir(pin), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(pin, data, 0600); err != nil {
		t.Fatal(err)
	}
	PinnedWorkerBinarySources.Set(&WorkerBinarySourceSnapshot{cacheRoot: cache, Entries: map[WorkerBinarySourceKey]WorkerBinarySourceResult{
		{Arch: "x86_64", Requirement: WorkerBinaryRequirementWindows}: {Availability: WorkerBinaryAvailabilityLocal{Path: pin}},
	}})
	replacement, err := PrepareResumeWorkerBinary(executor, &deferred.Refresh)
	if err != nil || replacement == nil {
		t.Fatalf("prepare missing root: %v", err)
	}
	replacement.Close()
	if uploads != 2 {
		t.Fatalf("missing root uploads = %d", uploads-1)
	}
}
