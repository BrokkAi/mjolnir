//go:build windows

package workerstaging

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/workerstore"
)

func TestWindowsPreparedPromotionUsesAdmittedExecutor(t *testing.T) {
	const session = "018f9dd2-a3b4-7c8d-9000-123456789abc"
	live, _ := liveStagingRegister(session, "hel.prepared-test.exe")
	prepared := &PreparedWorkerBinary{name: "hel.prepared-test.exe", live: live, cleanupNeeded: true, executor: &workerTestExecutor{execute: func(*core.CommandSpec) (core.CommandOutput, error) {
		return core.CommandOutput{}, errors.New("preparation executor used for promotion")
	}}, locator: core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorSshBare, Workspace: "workspace/" + session, SSH: &core.SshTarget{Destination: "test", Os: core.SshHostOsWindows}}, sessionID: session}
	defer prepared.Close()
	owner, err := store.WorkerTestPermit(context.Background(), session, "test promotion")
	if err != nil || owner == nil {
		t.Fatalf("permit: %v", err)
	}
	defer owner.Release()
	called := false
	admitted := &workerTestExecutor{execute: func(command *core.CommandSpec) (core.CommandOutput, error) {
		called = true
		return core.CommandOutput{}, nil
	}}
	if err := prepared.InstallWithExecutor(owner, admitted); err != nil || !called {
		t.Fatalf("called=%v err=%v", called, err)
	}
}

func TestWindowsPreparedWorkerCleanupAfterSwapFailure(t *testing.T) {
	for _, scenario := range []string{"admission refused", "promotion failed", "promotion succeeded"} {
		t.Run(scenario, func(t *testing.T) {
			dir := t.TempDir()
			storePath := filepath.Join(dir, "store")
			if err := os.MkdirAll(storePath, 0700); err != nil {
				t.Fatal(err)
			}
			image := filepath.Join(storePath, "image")
			pin := filepath.Join(dir, "hel.prepared-test.exe")
			if err := os.WriteFile(image, []byte("worker"), 0600); err != nil {
				t.Fatal(err)
			}
			if err := os.Link(image, pin); err != nil {
				t.Fatal(err)
			}
			const session = "018f9dd2-a3b4-7c8d-9000-123456789abc"
			live, _ := liveStagingRegister(session, filepath.Base(pin))
			executor := &workerTestExecutor{execute: func(command *core.CommandSpec) (core.CommandOutput, error) {
				switch command.Purpose {
				case "cleanup":
					return core.CommandOutput{}, workerstore.RemoveWindowsWorkerPin(storePath, pin)
				case "install the prepared Mjolnir worker":
					if scenario == "promotion failed" {
						return core.CommandOutput{}, errors.New("promotion failed")
					}
					return core.CommandOutput{}, os.Remove(pin)
				default:
					return core.CommandOutput{}, fmt.Errorf("unexpected command %q", command.Purpose)
				}
			}}
			prepared := &PreparedWorkerBinary{name: filepath.Base(pin), live: live, cleanupNeeded: true, cleanup: core.NewCommandSpec("unused", nil).WithPurpose("cleanup"), executor: executor, locator: core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorSshBare, Workspace: `workspace\` + session, SSH: &core.SshTarget{Destination: "test", Os: core.SshHostOsWindows}}, sessionID: session}
			func() {
				defer prepared.Close()
				if scenario == "admission refused" {
					gate := core.NewGate()
					gate.BeginDraining()
					if work, err := gate.EnterUnlessDraining("test swap"); err == nil {
						work.Release()
						t.Fatal("draining gate admitted swap")
					}
					return
				}
				owner, err := store.WorkerTestPermit(context.Background(), session, "test promotion")
				if err != nil || owner == nil {
					t.Fatalf("permit: %v", err)
				}
				defer owner.Release()
				err = prepared.Install(owner)
				if (err != nil) != (scenario == "promotion failed") {
					t.Fatalf("promotion: %v", err)
				}
				if scenario == "promotion failed" && !strings.Contains(err.Error(), "promotion failed") {
					t.Fatalf("did not reach promotion: %v", err)
				}
				if scenario == "promotion succeeded" && len(liveStagingNames(session)) != 0 {
					t.Fatal("promotion retained registration")
				}
			}()
			if _, err := os.Stat(pin); !os.IsNotExist(err) {
				t.Fatalf("prepared link remains: %v", err)
			}
			if names := liveStagingNames(session); len(names) != 0 {
				t.Fatalf("live registrations: %v", names)
			}
		})
	}
}
