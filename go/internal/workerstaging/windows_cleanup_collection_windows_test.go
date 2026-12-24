//go:build windows

package workerstaging

import (
	"context"
	"crypto/sha256"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
	"github.com/BrokkAi/mjolnir/go/internal/worker"
	"github.com/BrokkAi/mjolnir/go/internal/workerstore"
)

func TestWindowsPreparedCleanupSurvivesStoreCollection(t *testing.T) {
	const isolated = "MJ_TEST_WINDOWS_PREPARED_CLEANUP_COLLECTION"
	if os.Getenv(isolated) == "" {
		targets.NewIsolatedTest(targets.TestName("worker::tests", t.Name())).Env(isolated, "1").IsolatedStore(t.TempDir()).Run(t)
		return
	}
	dir := t.TempDir()
	storePath := filepath.Join(dir, "store")
	data := []byte(core.WorkerBuildStamp())
	source := filepath.Join(dir, "source.exe")
	if err := os.WriteFile(source, data, 0600); err != nil {
		t.Fatal(err)
	}
	digest := fmt.Sprintf("%x", sha256.Sum256(data))
	entry := filepath.Join(storePath, digest, "hel.exe")
	if err := os.MkdirAll(filepath.Dir(entry), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(entry, data, 0600); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-25 * time.Hour)
	if err := os.Chtimes(entry, old, old); err != nil {
		t.Fatal(err)
	}
	PinnedWorkerBinarySources.Set(&WorkerBinarySourceSnapshot{Entries: map[WorkerBinarySourceKey]WorkerBinarySourceResult{
		{Arch: "x86_64", Requirement: WorkerBinaryRequirementWindows}: {Availability: WorkerBinaryAvailabilityLocal{Path: source}},
	}})
	root := filepath.Join(dir, "session")
	if err := os.MkdirAll(root, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "owned"), []byte("session"), 0600); err != nil {
		t.Fatal(err)
	}
	executor := &workerTestExecutor{execute: func(command *core.CommandSpec) (core.CommandOutput, error) {
		if command.Purpose == "detect target platform" {
			return core.CommandOutput{Stdout: []byte("AMD64\n")}, nil
		}
		args := strings.Join(command.Args, " ")
		if command.Purpose == "verify shared Mjolnir worker" && strings.Contains(args, "ensure") {
			if err := workerstore.EnsureWindowsStoreEntry(storePath, digest); err != nil {
				return core.CommandOutput{}, err
			}
		} else if strings.Contains(args, "windows-cleanup") {
			if _, err := os.Stat(entry); err != nil {
				return core.CommandOutput{}, err
			}
			if err := worker.WindowsCleanup(root, false, []string{root}); err != nil {
				return core.CommandOutput{}, err
			}
		} else {
			t.Fatalf("unexpected target command %s: %s", command.Purpose, args)
		}
		return core.CommandOutput{Stderr: []byte("hel-run-start\n\nhel-run-exit: 0\n")}, nil
	}}
	locator := &core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorSshBare, SSH: &core.SshTarget{Destination: "test", Os: core.SshHostOsWindows}}
	if err := PrepareWindowsCleanupWorker(context.Background(), executor, locator); err != nil {
		t.Fatal(err)
	}
	other := []byte("another worker")
	otherDigest := fmt.Sprintf("%x", sha256.Sum256(other))
	upload := filepath.Join(dir, "upload.exe")
	if err := os.WriteFile(upload, other, 0600); err != nil {
		t.Fatal(err)
	}
	if err := workerstore.PublishAndLinkWindowsWorker(storePath, upload, otherDigest, ""); err != nil {
		t.Fatal(err)
	}
	if _, err := RunWindowsWorkerOperationForRecovery(executor, locator, []string{"windows-cleanup", "--root", root, "--path", root}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(root); !os.IsNotExist(err) {
		t.Fatalf("cleanup left session root: %v", err)
	}
}
