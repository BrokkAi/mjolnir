package workerstaging

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/sessiontypes"
)

func TestWindowsRecoveryStagingDoesNotWaitForPublisher(t *testing.T) {
	source := filepath.Join(t.TempDir(), "worker")
	if err := os.WriteFile(source, []byte(core.WorkerBuildStamp()), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("MJ_WORKER_BINARY", source)
	const session = "018f9dd2-a3b4-7c8d-9000-123456789abc"
	locator := core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorSshBare, Workspace: "workspace/" + session, SSH: &core.SshTarget{Destination: "publisher-test", Os: core.SshHostOsWindows}}
	digest, err := core.WorkerExecutableDigest(source)
	if err != nil {
		t.Fatal(err)
	}
	entry := windowsJoin(windowsJoin(WindowsWorkerStoreRoot(), digest), "hel.exe")
	guard := StoreGateFor(&locator, entry).TryLock("publisher", "upload")
	if guard == nil {
		t.Fatal("publisher did not acquire gate")
	}
	defer guard.Release()
	executor := &workerTestExecutor{execute: func(command *core.CommandSpec) (core.CommandOutput, error) {
		switch command.Purpose {
		case "detect target platform":
			return core.CommandOutput{Stdout: []byte("AMD64\n")}, nil
		case "test old digest":
			return core.CommandOutput{Stdout: []byte("old")}, nil
		default:
			return core.CommandOutput{}, fmt.Errorf("unexpected command %q", command.Purpose)
		}
	}}
	refresh := sessiontypes.DeferredWorkerBinaryRefresh{Locator: locator, SessionID: session, InstalledDigest: core.NewCommandSpec("unused", nil).WithPurpose("test old digest")}
	result := make(chan error, 1)
	go func() {
		prepared, err := PrepareRecoveryWorkerBinary(executor, &refresh)
		if prepared != nil {
			prepared.Close()
		}
		result <- err
	}()
	select {
	case err := <-result:
		if !errors.Is(err, ErrWindowsWorkerNeedsPreparation) {
			t.Fatalf("error=%v", err)
		}
	case <-time.After(time.Second):
		guard.Release()
		err := <-result
		t.Fatalf("permit-held staging waited for the publisher: %v", err)
	}
	if names := liveStagingNames(session); len(names) != 0 {
		t.Fatalf("staging registration leaked: %v", names)
	}
}

func TestWindowsWorkerLinkCollectionIsBestEffort(t *testing.T) {
	source := filepath.Join(t.TempDir(), "worker")
	if err := os.WriteFile(source, []byte("worker"), 0600); err != nil {
		t.Fatal(err)
	}
	ssh := &core.SshTarget{Destination: "collection-test", Os: core.SshHostOsWindows}
	locator := &core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorSshBare, SSH: ssh}
	for _, admitted := range []bool{true, false} {
		t.Run(fmt.Sprint("admitted=", admitted), func(t *testing.T) {
			collected := 0
			executor := &workerTestExecutor{execute: func(command *core.CommandSpec) (core.CommandOutput, error) {
				switch command.Purpose {
				case "verify shared Mjolnir worker":
					return core.CommandOutput{}, nil
				case "link shared Mjolnir worker":
					if strings.Contains(strings.Join(command.Args, " "), "try-link") != admitted {
						return core.CommandOutput{}, errors.New("wrong link mode")
					}
					return core.CommandOutput{}, nil
				case "collect unused worker builds":
					collected++
					return core.CommandOutput{}, errors.New("collection failed")
				default:
					return core.CommandOutput{}, fmt.Errorf("unexpected command %q", command.Purpose)
				}
			}}
			err := installWindowsWorkerBinaryMode(executor, ssh, locator, "", source, `root\hel.exe`, !admitted)
			if err != nil || (admitted && collected != 0) || (!admitted && collected != 1) {
				t.Fatalf("err=%v collected=%d", err, collected)
			}
		})
	}
}

func TestWindowsWorkerLinkContentionNeedsPreparation(t *testing.T) {
	source := filepath.Join(t.TempDir(), "worker")
	if err := os.WriteFile(source, []byte("worker"), 0600); err != nil {
		t.Fatal(err)
	}
	ssh := &core.SshTarget{Destination: "busy-test", Os: core.SshHostOsWindows}
	locator := &core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorSshBare, SSH: ssh}
	executor := &workerTestExecutor{execute: func(command *core.CommandSpec) (core.CommandOutput, error) {
		switch command.Purpose {
		case "verify shared Mjolnir worker":
			return core.CommandOutput{}, nil
		case "link shared Mjolnir worker":
			return core.CommandOutput{Status: WindowsStoreBusyExitCode}, nil
		default:
			return core.CommandOutput{}, fmt.Errorf("unexpected command %q", command.Purpose)
		}
	}}
	err := installWindowsWorkerBinaryMode(executor, ssh, locator, "", source, `root\hel.exe`, false)
	if !errors.Is(err, ErrWindowsWorkerNeedsPreparation) {
		t.Fatalf("error=%v", err)
	}
}
