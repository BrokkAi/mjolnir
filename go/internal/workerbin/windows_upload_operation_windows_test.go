package workerbin

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
)

type nativeUploadRunner struct{ executable string }

func (nativeUploadRunner) StageControlWorker(core.CommandExecutor, *core.TargetsTargetLocator, string, string) error {
	return fmt.Errorf("unexpected worker staging")
}
func (nativeUploadRunner) CheckLocalWindowsOwner(string) error {
	return fmt.Errorf("unexpected owner check")
}
func (nativeUploadRunner) StopLocalWindowsOwner(string) error {
	return fmt.Errorf("unexpected owner stop")
}
func (nativeUploadRunner) RunWindowsStoreOperation(core.CommandExecutor, *core.TargetsTargetLocator, []string) (core.CommandOutput, error) {
	return core.CommandOutput{}, fmt.Errorf("unexpected store operation")
}
func (r nativeUploadRunner) RunWindowsStoreOperationWithInputFile(executor core.CommandExecutor, _ *core.TargetsTargetLocator, args []string, source string) (core.CommandOutput, error) {
	file, err := os.Open(source)
	if err != nil {
		return core.CommandOutput{}, err
	}
	defer func() { _ = file.Close() }()
	command := core.NewCommandSpec(r.executable, append([]string{"worker"}, args...))
	return executor.ExecuteWithStdin(&command, file)
}

func TestWindowsUploadOperationNative(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	source, dest := filepath.Join(dir, "source"), filepath.Join(dir, "archive")
	data := bytes.Repeat([]byte("checkpoint bytes"), 16384)
	if err := os.WriteFile(source, data, 0600); err != nil {
		t.Fatal(err)
	}
	locator := &core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorSshBare, SSH: &core.SshTarget{Destination: "test", Os: core.SshHostOsWindows}}
	if err := targets.OperationsFor(locator, nativeUploadRunner{exe}).UploadWindowsFile(core.ProcessExecutor{}, source, dest); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(dest)
	if err != nil || !bytes.Equal(got, data) {
		t.Fatalf("uploaded %d bytes: %v", len(got), err)
	}
}
