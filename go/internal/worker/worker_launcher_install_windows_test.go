//go:build windows

package worker

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
	"github.com/BrokkAi/mjolnir/go/internal/workerstaging"
	"github.com/BrokkAi/mjolnir/go/internal/workerstore"
	"golang.org/x/sys/windows"
)

// The child calls the real store operations through the same argv contract as
// worker windows-store, without requiring a Go toolchain on the test host.
func init() {
	if marker := os.Getenv("MJ_TEST_GIT_IDENTITY_STALL"); marker != "" && strings.EqualFold(strings.TrimSuffix(strings.ToLower(filepath.Base(os.Args[0])), ".exe"), "git") {
		cwd, err := os.Getwd()
		if err != nil {
			os.Exit(2)
		}
		record, err := json.Marshal(gitIdentityFixtureRecord{Cwd: cwd, Home: os.Getenv("HOME"), Global: os.Getenv("GIT_CONFIG_GLOBAL"), Marker: os.Getenv("LAUNCH_MARKER"), Args: os.Args[1:]})
		if err != nil || os.WriteFile(marker, record, 0o600) != nil {
			os.Exit(2)
		}
		for {
			time.Sleep(time.Hour)
		}
	}
	if path := os.Getenv("MJ_TEST_LAUNCHER_LOCK_HOLDER"); path != "" {
		file, err := os.OpenFile(filepath.Join(path, ".lock"), os.O_CREATE|os.O_RDWR, 0o600)
		if err != nil {
			os.Exit(2)
		}
		if err := windows.LockFileEx(windows.Handle(file.Fd()), windows.LOCKFILE_EXCLUSIVE_LOCK, 0, 1, 0, new(windows.Overlapped)); err != nil {
			os.Exit(2)
		}
		if err := os.WriteFile(filepath.Join(path, "held"), nil, 0o600); err != nil {
			os.Exit(2)
		}
		for {
			time.Sleep(time.Hour)
		}
	}
	if os.Getenv("MJ_TEST_GIT_PIN_HELPER") != "1" {
		return
	}
	if len(os.Args) < 3 || os.Args[1] != "worker" || os.Args[2] != "windows-store" {
		return
	}
	if marker := os.Getenv("MJ_TEST_STORE_COMMAND_MARKER"); marker != "" {
		if err := os.WriteFile(marker, nil, 0o600); err != nil {
			os.Exit(2)
		}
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
		if marker := os.Getenv("MJ_TEST_STORE_ENSURE_STARTED"); marker != "" {
			if err = os.WriteFile(marker, nil, 0o600); err != nil {
				break
			}
		}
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

// The store lock belongs to another process. It may outlive the login budget;
// the visible launcher step has no deadline and cancellation ends its wait.
func TestWindowsLauncherStoreWaitIsItsOwnCancellablePreparationStep(t *testing.T) {
	t.Setenv("MJ_TEST_GIT_PIN_HELPER", "1")
	root := core.ShortTempDir(t)
	store := filepath.Join(root, "store")
	if err := os.MkdirAll(store, 0o700); err != nil {
		t.Fatal(err)
	}
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	worker := filepath.Join(root, "hel.exe")
	if err := os.Link(self, worker); err != nil {
		t.Fatal(err)
	}
	digest, err := workerstore.WindowsFileDigest(worker)
	if err != nil {
		t.Fatal(err)
	}
	entry := filepath.Join(store, digest, "hel.exe")
	if err := os.MkdirAll(filepath.Dir(entry), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(worker, entry); err != nil {
		t.Fatal(err)
	}
	holderCtx, stopHolder := context.WithCancel(context.Background())
	holderDone := make(chan struct{})
	var holderErr error
	command := exec.Command(self)
	command.Env = append(os.Environ(), "MJ_TEST_LAUNCHER_LOCK_HOLDER="+store)
	go func() { _, holderErr = core.Capture(holderCtx, command); close(holderDone) }()
	t.Cleanup(func() { stopHolder(); <-holderDone })
	held := filepath.Join(store, "held")
	deadline := time.Now().Add(30 * time.Second)
	for {
		if _, err := os.Stat(held); err == nil {
			break
		} else if !os.IsNotExist(err) {
			t.Fatal(err)
		}
		select {
		case <-holderDone:
			t.Fatalf("lock holder exited before taking lock: %v", holderErr)
		default:
		}
		if time.Now().After(deadline) {
			t.Fatal("lock holder did not acquire store lock")
		}
		time.Sleep(10 * time.Millisecond)
	}
	ensureStarted := filepath.Join(store, "ensure-started")
	t.Setenv("MJ_TEST_STORE_ENSURE_STARTED", ensureStarted)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	launch := launchConfig(root)
	launch.WindowsWorkerStore = store
	status := async.NewWatchCell(preparationSnapshot{})
	done := make(chan error, 1)
	go func() { _, err := prepareHarnessPrivate(ctx, root, &launch, nil, status, false); done <- err }()
	deadline = time.Now().Add(30 * time.Second)
	for {
		snapshot := status.Borrow()
		if state, ok := snapshot.state.(core.HarnessPreparationPreparing); ok && state.Step == "launcher-preparation" {
			if !snapshot.stepDeadline.IsZero() {
				t.Fatalf("store wait has a deadline: %v", snapshot.stepDeadline)
			}
			break
		}
		select {
		case err := <-done:
			t.Fatalf("preparation ended before the launcher step: %v", err)
		default:
		}
		if time.Now().After(deadline) {
			t.Fatal("login did not reach the launcher step")
		}
		time.Sleep(10 * time.Millisecond)
	}
	deadline = time.Now().Add(30 * time.Second)
	for {
		if _, err := os.Stat(ensureStarted); err == nil {
			break
		} else if !os.IsNotExist(err) {
			t.Fatal(err)
		}
		select {
		case err := <-done:
			t.Fatalf("launcher stopped before entering the store: %v", err)
		default:
		}
		if time.Now().After(deadline) {
			t.Fatal("launcher did not enter the store operation")
		}
		time.Sleep(10 * time.Millisecond)
	}
	setups, err := filepath.Glob(filepath.Join(root, gitSetupPrefix+"*"))
	if err != nil || len(setups) != 1 {
		t.Fatalf("private setup while waiting = %v, %v", setups, err)
	}
	if _, err := os.Stat(filepath.Join(setups[0], "gitconfig")); err != nil {
		t.Fatalf("Git config was not written before store work: %v", err)
	}
	if _, err := os.Stat(filepath.Join(setups[0], "bin", "gh.exe")); !os.IsNotExist(err) {
		t.Fatalf("launcher appeared while store was locked: %v", err)
	}
	select {
	case err := <-done:
		t.Fatalf("preparation did not wait for the held store: %v", err)
	case <-time.After(250 * time.Millisecond):
	}
	cancel()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("cancelled launcher preparation succeeded")
		}
	case <-time.After(10 * time.Second):
		t.Fatal("launcher preparation did not respond to cancellation")
	}
	deadline = time.Now().Add(10 * time.Second)
	for {
		setups, err := filepath.Glob(filepath.Join(root, gitSetupPrefix+"*"))
		if err != nil {
			t.Fatal(err)
		}
		if len(setups) == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("cancelled setup still exists: %v", setups)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestWindowsLauncherGitIdentityProbeCancels(t *testing.T) {
	root := core.ShortTempDir(t)
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Link(self, filepath.Join(root, "git.exe")); err != nil {
		t.Fatal(err)
	}
	marker := filepath.Join(root, "git-started")
	t.Setenv("MJ_TEST_GIT_IDENTITY_STALL", marker)
	t.Setenv("PATH", root+string(os.PathListSeparator)+os.Getenv("PATH"))
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { _, err := gitAuthorIdentity(ctx, root, nil, nil, nil); done <- err }()
	deadline := time.Now().Add(30 * time.Second)
	for {
		if _, err := os.Stat(marker); err == nil {
			break
		} else if !os.IsNotExist(err) {
			t.Fatal(err)
		}
		select {
		case err := <-done:
			t.Fatalf("Git probe stopped before cancellation: %v", err)
		default:
		}
		if time.Now().After(deadline) {
			t.Fatal("Git identity probe did not start")
		}
		time.Sleep(10 * time.Millisecond)
	}
	cancel()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("cancelled Git identity probe succeeded")
		}
	case <-time.After(10 * time.Second):
		t.Fatal("Git identity probe did not stop when cancelled")
	}
}

// A stalled identity probe must consume the login budget before any store
// subprocess starts, using the same private cwd and environment as setup.
func TestWindowsLauncherIdentityUsesLoginBudgetBeforeStore(t *testing.T) {
	root := core.ShortTempDir(t)
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	bin := filepath.Join(root, "fake-bin")
	if err := os.Mkdir(bin, 0o700); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{filepath.Join(bin, "git.exe"), filepath.Join(root, "hel.exe")} {
		if err := os.Link(self, path); err != nil {
			t.Fatal(err)
		}
	}
	gitMarker := filepath.Join(root, "git-started")
	storeMarker := filepath.Join(root, "store-started")
	personHome := filepath.Join(root, "person-home")
	global := filepath.Join(root, "original-gitconfig")
	include := filepath.Join(root, "custom include")
	t.Setenv("HOME", personHome)
	t.Setenv("USERPROFILE", personHome)
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("MJ_TEST_GIT_IDENTITY_STALL", gitMarker)
	t.Setenv("MJ_TEST_GIT_PIN_HELPER", "1")
	t.Setenv("MJ_TEST_STORE_COMMAND_MARKER", storeMarker)
	launch := launchConfig(root)
	launch.WindowsWorkerStore = filepath.Join(root, "store")
	launch.NoGithubCredentials = true
	launch.Environment["HOME"] = filepath.Join(root, "harness-home")
	launch.Environment["GIT_CONFIG_GLOBAL"] = global
	launch.Environment["LAUNCH_MARKER"] = "from-session"
	launch.TargetEnvironment[core.SessionGitConfigIncludePath] = include
	status := async.NewWatchCell(preparationSnapshot{})
	_, err = prepareHarnessPrivateWithLoginTimeout(context.Background(), root, &launch, nil, status, false, 2*time.Second)
	if err == nil || !strings.Contains(err.Error(), "login-resolve") || !strings.Contains(err.Error(), "deadline") {
		t.Fatalf("stalled identity did not consume login budget: %v", err)
	}
	if state, ok := status.Borrow().state.(core.HarnessPreparationPreparing); !ok || state.Step != "login-resolve" {
		t.Fatalf("wrong preparation step: %#v", status.Borrow().state)
	}
	if _, err := os.Stat(storeMarker); !os.IsNotExist(err) {
		t.Fatalf("store command started before identity returned: %v", err)
	}
	data, err := os.ReadFile(gitMarker)
	if err != nil {
		t.Fatalf("identity probe did not run: %v", err)
	}
	var record gitIdentityFixtureRecord
	if err := json.Unmarshal(data, &record); err != nil {
		t.Fatal(err)
	}
	if filepath.Dir(record.Cwd) != root || !strings.HasPrefix(filepath.Base(record.Cwd), gitSetupPrefix) {
		t.Fatalf("identity cwd = %q, want private setup under %q", record.Cwd, root)
	}
	if record.Home != personHome || record.Global != global || record.Marker != "from-session" {
		t.Fatalf("identity environment = %#v", record)
	}
	if len(record.Args) < 2 || record.Args[0] != "-c" || record.Args[1] != "include.path="+include {
		t.Fatalf("identity arguments = %q", record.Args)
	}
	deadline := time.Now().Add(10 * time.Second)
	for {
		setups, err := filepath.Glob(filepath.Join(root, gitSetupPrefix+"*"))
		if err != nil {
			t.Fatal(err)
		}
		if len(setups) == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed-out setup still exists: %v", setups)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

type gitIdentityFixtureRecord struct {
	Cwd, Home, Global, Marker string
	Args                      []string
}
