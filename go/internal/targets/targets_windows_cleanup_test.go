package targets

import (
	"fmt"
	"reflect"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

func (*windowsFallbackFixture) RunWindowsStoreOperation(core.CommandExecutor, *core.TargetsTargetLocator, []string) (core.CommandOutput, error) {
	return core.CommandOutput{}, fmt.Errorf("unexpected Windows store operation")
}

type windowsCleanupFixture struct {
	args   []string
	output core.CommandOutput
	err    error
}

func (*windowsCleanupFixture) StageControlWorker(core.CommandExecutor, *core.TargetsTargetLocator, string, string) error {
	return fmt.Errorf("unexpected staging")
}
func (*windowsCleanupFixture) CheckLocalWindowsOwner(string) error {
	return fmt.Errorf("unexpected local owner check")
}
func (*windowsCleanupFixture) StopLocalWindowsOwner(string) error {
	return fmt.Errorf("unexpected local owner stop")
}
func (f *windowsCleanupFixture) RunWindowsStoreOperation(_ core.CommandExecutor, _ *core.TargetsTargetLocator, args []string) (core.CommandOutput, error) {
	f.args = args
	return f.output, f.err
}

func TestWindowsCloseUsesExactOwnedPathsThroughStore(t *testing.T) {
	locator := windowsLocator()
	plan, err := ClosePlan(locator, windowsWorkerSession)
	if err != nil {
		t.Fatal(err)
	}
	fixture := &windowsCleanupFixture{}
	if _, err := plan.Execute(&testExecutor{}, fixture); err != nil {
		t.Fatal(err)
	}
	root, err := core.WorkerRoot(locator, windowsWorkerSession)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"windows-cleanup", "--root", root, "--stop", "--path", locator.Workspace, "--path", root, "--path", sessionProfileRoot(locator, windowsWorkerSession)}
	if !reflect.DeepEqual(fixture.args, want) {
		t.Fatalf("args = %#v, want %#v", fixture.args, want)
	}
	stopped, err := CloseStoppedTargetPlan(stoppedWindowsWorker{locator: locator, root: root})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := stopped.Execute(&testExecutor{}, fixture); err != nil {
		t.Fatal(err)
	}
	stoppedWant := append([]string{}, want[:3]...)
	stoppedWant = append(stoppedWant, want[4:]...)
	if !reflect.DeepEqual(fixture.args, stoppedWant) {
		t.Fatalf("stopped args = %#v, want %#v", fixture.args, stoppedWant)
	}
	if _, err := plan.CommandsWithoutStaging(); err == nil {
		t.Fatal("plan bypassed store runner")
	}
	fixture.err = fmt.Errorf("unavailable")
	if _, err := plan.Execute(&testExecutor{}, fixture); err == nil || !strings.Contains(err.Error(), "retry") {
		t.Fatalf("missing retry guidance: %v", err)
	}
}

func TestWindowsBorrowedCleanupUsesOnlyOwnedPathsThroughStore(t *testing.T) {
	locator := windowsLocator()
	child := windowsWorkerSession
	locator.WorkerID = &child
	locator.Workspace = `.local\share\hel\workspaces\parent-session`
	root, err := core.WorkerRoot(locator, windowsWorkerSession)
	if err != nil {
		t.Fatal(err)
	}
	plan, err := BorrowedWorkerCleanupPlan(locator, windowsWorkerSession)
	if err != nil {
		t.Fatal(err)
	}
	fixture := &windowsCleanupFixture{}
	if _, err := plan.Execute(&testExecutor{}, fixture); err != nil {
		t.Fatal(err)
	}
	want := []string{"windows-cleanup", "--root", root, "--stop", "--path", root, "--path", sessionProfileRoot(locator, windowsWorkerSession)}
	if !reflect.DeepEqual(fixture.args, want) {
		t.Fatalf("args = %#v, want %#v", fixture.args, want)
	}
	stopped, err := StoppedBorrowedWorkerCleanupPlan(stoppedWindowsWorker{locator: locator, root: root})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := stopped.Execute(&testExecutor{}, fixture); err != nil {
		t.Fatal(err)
	}
	stoppedWant := append(append([]string{}, want[:3]...), want[4:]...)
	if !reflect.DeepEqual(fixture.args, stoppedWant) {
		t.Fatalf("stopped args = %#v, want %#v", fixture.args, stoppedWant)
	}
	if _, err := plan.CommandsWithoutStaging(); err == nil {
		t.Fatal("cleanup bypassed the read-only store runner")
	}
	fixture.err = fmt.Errorf("pinned helper unavailable")
	if _, err := plan.Execute(&testExecutor{}, fixture); err == nil || !strings.Contains(err.Error(), "pinned helper unavailable") {
		t.Fatalf("missing helper error = %v", err)
	}
}
