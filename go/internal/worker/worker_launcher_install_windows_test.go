//go:build windows

package worker

import (
	"context"
	"crypto/sha256"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
	"github.com/BrokkAi/mjolnir/go/internal/workerstaging"
	"github.com/BrokkAi/mjolnir/go/internal/workerstore"
	"golang.org/x/sys/windows"
)

// The child calls the real store operations through the same argv contract as
// worker windows-store, without requiring a Go toolchain on the test host.
func init() {
	if os.Getenv("MJ_TEST_GIT_PIN_HELPER") != "1" {
		return
	}
	if len(os.Args) < 3 || os.Args[1] != "worker" || os.Args[2] != "windows-store" {
		return
	}
	flags := flag.NewFlagSet("windows-store", flag.ContinueOnError)
	operation := flags.String("operation", "", "")
	store := flags.String("store", "", "")
	digest := flags.String("expected-digest", "", "")
	root := flags.String("root", "", "")
	if err := flags.Parse(os.Args[3:]); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(2)
	}
	var err error
	switch *operation {
	case "digest":
		var value string
		value, err = workerstore.WindowsFileDigest(*root)
		if err == nil {
			fmt.Println(value)
		}
	case "ensure":
		err = workerstore.EnsureWindowsStoreEntry(*store, *digest)
	case "link":
		err = workerstore.LinkWindowsWorker(*store, *digest, *root)
		if err == nil && filepath.Base(*root) == os.Getenv("MJ_TEST_GIT_PIN_LOST_RESULT") {
			err = fmt.Errorf("simulated lost link result")
		}
	case "remove-pin":
		err = workerstore.RemoveWindowsWorkerPin(*store, *root)
	default:
		err = fmt.Errorf("unknown operation %q", *operation)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	os.Exit(0)
}

func TestWindowsLauncherInstallerPinsAndRemovesGeneration(t *testing.T) {
	for _, local := range []bool{false, true} {
		t.Run(map[bool]string{false: "ssh-home-relative", true: "local-data-layout"}[local], func(t *testing.T) {
			testWindowsLauncherInstaller(t, local)
		})
	}
}

func testWindowsLauncherInstaller(t *testing.T, local bool) {
	t.Setenv("MJ_TEST_GIT_PIN_HELPER", "1")
	temp := core.ShortTempDir(t)
	t.Setenv("USERPROFILE", temp)
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	copyFile := func(source, destination string) {
		t.Helper()
		in, err := os.Open(source)
		if err != nil {
			t.Fatal(err)
		}
		defer in.Close()
		out, err := os.Create(destination)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := io.Copy(out, in); err != nil {
			out.Close()
			t.Fatal(err)
		}
		if err := out.Close(); err != nil {
			t.Fatal(err)
		}
	}
	root := filepath.Join(temp, core.WindowsWorkerDataRoot(), "workers", "session")
	storePath := filepath.Join(core.WindowsWorkerDataRoot(), "worker-binaries")
	actualStore := filepath.Join(temp, storePath)
	if local {
		root = filepath.Join(temp, "data", "workers", "session")
		storePath = filepath.Join(filepath.Dir(root), "worker-binaries")
		actualStore = storePath
	}
	bin := filepath.Join(root, "harness-git-test space", "bin")
	if err := os.MkdirAll(bin, 0o700); err != nil {
		t.Fatal(err)
	}
	worker := filepath.Join(root, "hel.exe")
	copyFile(executable, worker)
	digest, err := workerstore.WindowsFileDigest(worker)
	if err != nil {
		t.Fatal(err)
	}
	entry := filepath.Join(actualStore, digest, "hel.exe")
	if err := os.MkdirAll(filepath.Dir(entry), 0o700); err != nil {
		t.Fatal(err)
	}
	copyFile(worker, entry)
	count := func() uint32 {
		t.Helper()
		file, err := core.OpenWindowsFile(entry, windows.FILE_READ_ATTRIBUTES, windows.OPEN_EXISTING, windows.FILE_ATTRIBUTE_NORMAL)
		if err != nil {
			t.Fatal(err)
		}
		defer file.Close()
		var info windows.ByHandleFileInformation
		if err := windows.GetFileInformationByHandle(windows.Handle(file.Fd()), &info); err != nil {
			t.Fatal(err)
		}
		return info.NumberOfLinks
	}
	before := count()
	setup := &gitSetup{path: filepath.Dir(bin)}
	if _, err := sessionLauncherInstaller(context.Background(), root, "", setup); err == nil || !strings.Contains(err.Error(), "no store path") {
		t.Fatalf("missing store did not report its cause: %v", err)
	}
	if !local {
		// Recovery detects the old launch's different digest and writes the
		// staging-selected SSH store before restarting the worker.
		legacy := launchConfig(root)
		launchFile := filepath.Join(root, "launch.json")
		if err := legacy.Write(launchFile); err != nil {
			t.Fatal(err)
		}
		updated := legacy
		updated.WindowsWorkerStore = storePath
		locator := &core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorSshBare, SSH: &core.SshTarget{Destination: "test", Os: core.SshHostOsWindows}, Workspace: `C:\workspace\` + legacy.SessionID}
		plan, err := workerstaging.WorkerLaunchRefreshPlan(locator, legacy.SessionID, &updated)
		if err != nil {
			t.Fatal(err)
		}
		executor := &launcherRecoveryExecutor{path: launchFile}
		if err := sessionruntime.RefreshWorkerLaunchIfStale(executor, &plan); err != nil {
			t.Fatal(err)
		}
		if !executor.replaced {
			t.Fatal("stale launch was not refreshed")
		}
		refreshed, err := core.WorkerLaunchConfigRead(launchFile)
		if err != nil {
			t.Fatal(err)
		}
		storePath = refreshed.WindowsWorkerStore
	}
	install, err := sessionLauncherInstaller(context.Background(), root, storePath, setup)
	if err != nil {
		t.Fatal(err)
	}
	if err := install(bin, launcherGh, launcherGit, launcherGitSSH, launcherSlopcop); err != nil {
		t.Fatal(err)
	}
	if got := count(); got != before+4 {
		t.Fatalf("links = %d, want %d", got, before+4)
	}
	setup.remove()
	if got := count(); got != before {
		t.Fatalf("links after rejected generation = %d, want %d", got, before)
	}
	if err := os.MkdirAll(bin, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("MJ_TEST_GIT_PIN_LOST_RESULT", "git.exe")
	setup = &gitSetup{path: filepath.Dir(bin)}
	install, err = sessionLauncherInstaller(context.Background(), root, storePath, setup)
	if err != nil {
		t.Fatal(err)
	}
	if err := install(bin, launcherGh, launcherGit); err == nil {
		t.Fatal("accepted a lost link result")
	}
	setup.remove()
	if got := count(); got != before {
		t.Fatalf("lost link result left pins: %d, want %d", got, before)
	}
}

// launcherRecoveryExecutor maps the SSH digest and private write in a recovery
// plan onto one local file, so the real refresh decision sees stale bytes.
type launcherRecoveryExecutor struct {
	core.ProcessExecutor
	path     string
	replaced bool
}

func (e *launcherRecoveryExecutor) Execute(command *core.CommandSpec) (core.CommandOutput, error) {
	if data, ok := command.SensitiveStdin(); ok {
		e.replaced = true
		return core.CommandOutput{}, os.WriteFile(e.path, data, 0o600)
	}
	data, err := os.ReadFile(e.path)
	if err != nil {
		return core.CommandOutput{}, err
	}
	digest := sha256.Sum256(data)
	return core.CommandOutput{Stdout: []byte(fmt.Sprintf("%x\n", digest))}, nil
}
