//go:build unix

package sessionruntime

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/sessiontypes"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
	"github.com/BrokkAi/mjolnir/go/internal/workerstaging"
)

func TestRecoveryReportsWorkerCrash(t *testing.T) {
	if !isolatedProjectionChild(t, "MJ_TEST_WORKER_CRASH_RECOVERY") {
		return
	}
	writer := store.InstallIsolatedTestWriter()
	defer writer.Shutdown()
	RegisterLeasedRelaySession()
	id := core.LeasedRelaySession
	record, err := store.ReadDurableSessionRecord(id)
	if err != nil || record == nil {
		t.Fatalf("read session: %v", err)
	}
	record.Target = smRecoverySourceTarget()
	if err := store.SaveSession(record); err != nil {
		t.Fatal(err)
	}

	buildDir := t.TempDir()
	module, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	stamp := filepath.Join(buildDir, "stamp.go")
	if err := os.WriteFile(stamp, []byte(fmt.Sprintf("package main\nconst workerBuildStampLiteral = \"\\x00MJ-WORKER-BUILD:%s+%040d\\x00\"\n", core.PackageVersion, 0)), 0600); err != nil {
		t.Fatal(err)
	}
	overlayData, err := json.Marshal(map[string]any{"Replace": map[string]string{filepath.Join(module, "cmd", "mj-worker", "stamp.go"): stamp}})
	if err != nil {
		t.Fatal(err)
	}
	overlay := filepath.Join(buildDir, "overlay.json")
	if err := os.WriteFile(overlay, overlayData, 0600); err != nil {
		t.Fatal(err)
	}
	binary := filepath.Join(buildDir, "hel")
	build := exec.Command("go", "build", "-buildvcs=false", "-overlay", overlay, "-ldflags", fmt.Sprintf("-X github.com/BrokkAi/mjolnir/go/internal/buildid.buildRevision=%040d", 0), "-o", binary, "./cmd/mj-worker")
	build.Dir = module
	if output, err := core.RunCapturingStdout(build); err != nil {
		t.Fatalf("build worker: %v: %s", err, output.Stderr)
	}

	root := t.TempDir()
	if err := syscall.Mkfifo(filepath.Join(root, "config-fifo"), 0600); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(binary, "worker", "run", "--root", root, "--config", filepath.Join(root, "config-fifo"))
	childLog, err := os.Create(filepath.Join(buildDir, "worker-stderr"))
	if err != nil {
		t.Fatal(err)
	}
	defer childLog.Close()
	cmd.Stderr = childLog
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = cmd.Process.Kill(); _ = cmd.Wait() }()
	crash := filepath.Join(root, "worker-crash.txt")
	deadline := time.Now().Add(10 * time.Second)
	for {
		if data, err := os.ReadFile(crash); err == nil && bytes.Contains(data, []byte("\n")) {
			break
		}
		if time.Now().After(deadline) {
			data, _ := os.ReadFile(childLog.Name())
			t.Fatalf("worker did not create crash file: %s", data)
		}
		time.Sleep(10 * time.Millisecond)
	}
	f, err := os.OpenFile(crash, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = f.WriteString("panic: test crash\n"); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	if err := cmd.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	_ = cmd.Wait()
	locator := &core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorLocalBare, WorkerRoot: root}
	exit := workerstaging.WorkerExitRecordReadOf(locator, root)
	read := workerstaging.WorkerCrashTakeOf(locator, root)
	plan := sessiontypes.WorkerRecoveryPlan{SourceTarget: smRecoverySourceTarget(), ExitRecord: &exit, CrashTake: &read,
		LivenessProbe: smControlPlan(core.NewCommandSpec("printf", []string{"dead"})),
		Restart:       recoveryRestartPlan("restart", core.NewCommandSpec("true", nil))}
	var logs bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	defer slog.SetDefault(previous)
	goodRestart := plan.Restart
	plan.Restart = recoveryRestartPlan("failed restart", core.NewCommandSpec("false", nil))
	for i := range 2 {
		if _, err := RecoverWorkerControlled(context.Background(), plan, false, &id, core.ProcessExecutor{}); err == nil {
			t.Fatal("restart should fail")
		}
		if strings.Count(logs.String(), "session worker crashed") != 1 {
			t.Fatalf("pass %d: %s", i, logs.String())
		}
		data, err := os.ReadFile(filepath.Join(root, "worker-crash.previous.txt"))
		if err != nil || !bytes.Contains(data, []byte("panic: test crash")) {
			t.Fatalf("retired crash: %q %v", data, err)
		}
		if _, err := os.Stat(crash); !os.IsNotExist(err) {
			t.Fatalf("crash file remains: %v", err)
		}
	}
	plan.Restart = goodRestart
	outcome, err := RecoverWorkerControlled(context.Background(), plan, false, &id, core.ProcessExecutor{})
	if err != nil || outcome.Kind != WorkerRecoveryOutcomeKindRestartedDead {
		t.Fatalf("recovery: %+v %v", outcome, err)
	}
	if strings.Count(logs.String(), "session worker crashed") != 1 || !strings.Contains(logs.String(), "category=panic") || !strings.Contains(logs.String(), "session_id="+id) {
		t.Fatalf("missing crash record: %s", logs.String())
	}
	// A later death without a crash leaves only a header; taking it must not
	// overwrite the evidence of the earlier crash.
	if err := os.WriteFile(crash, []byte("mj-crash {}\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := RecoverWorkerControlled(context.Background(), plan, false, &id, core.ProcessExecutor{}); err != nil {
		t.Fatal(err)
	}
	if data, err := os.ReadFile(filepath.Join(root, "worker-crash.previous.txt")); err != nil || !bytes.Contains(data, []byte("panic: test crash")) {
		t.Fatalf("header-only take replaced the crash evidence: %q %v", data, err)
	}
	if _, err := os.Stat(crash); !os.IsNotExist(err) || strings.Count(logs.String(), "session worker crashed") != 1 {
		t.Fatalf("header-only file: %v: %s", err, logs.String())
	}
	bad := core.NewCommandSpec("false", nil).WithPurpose("failing crash read")
	plan.CrashTake = &targets.WorkerCrashTake{Command: &bad}
	outcome, err = RecoverWorkerControlled(context.Background(), plan, false, &id, core.ProcessExecutor{})
	if err != nil || outcome.Kind != WorkerRecoveryOutcomeKindRestartedDead {
		t.Fatalf("read failure changed recovery: %+v %v", outcome, err)
	}
	if !strings.Contains(logs.String(), "could not take session worker crash file") {
		t.Fatalf("missing read warning: %s", logs.String())
	}
}
