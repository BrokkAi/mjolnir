//go:build windows

package workerstaging

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

func TestMain(m *testing.M) {
	if directory := os.Getenv("MJ_TEST_STORE_LOCK_HOLDER"); directory != "" {
		err := withWindowsStoreLock(directory, func() error {
			if err := os.WriteFile(filepath.Join(directory, "held"), []byte("held"), 0600); err != nil {
				return err
			}
			for {
				if _, err := os.Stat(filepath.Join(directory, "release")); err == nil {
					return nil
				}
				time.Sleep(10 * time.Millisecond)
			}
		})
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		os.Exit(0)
	}
	if os.Getenv("MJ_STORE_HELPER") == "1" {
		for {
			time.Sleep(time.Hour)
		}
	}
	os.Exit(m.Run())
}

func TestWindowsTryLinkDoesNotWaitForOtherProcess(t *testing.T) {
	directory := t.TempDir()
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	command := exec.Command(executable)
	command.Env = append(os.Environ(), "MJ_TEST_STORE_LOCK_HOLDER="+directory)
	if err := command.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = command.Process.Kill(); _ = command.Wait() }()
	deadline := time.Now().Add(10 * time.Second)
	for {
		if _, err := os.Stat(filepath.Join(directory, "held")); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("lock holder did not start")
		}
		time.Sleep(10 * time.Millisecond)
	}
	source := filepath.Join(directory, "source")
	if err := os.WriteFile(source, []byte("worker"), 0600); err != nil {
		t.Fatal(err)
	}
	digest, err := core.WorkerExecutableDigest(source)
	if err != nil {
		t.Fatal(err)
	}
	ssh := &core.SshTarget{Destination: "native-lock-test", Os: core.SshHostOsWindows}
	locator := &core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorSshBare, SSH: ssh}
	executor := &workerTestExecutor{execute: func(command *core.CommandSpec) (core.CommandOutput, error) {
		switch command.Purpose {
		case "verify shared Mjolnir worker":
			return core.CommandOutput{}, nil
		case "link shared Mjolnir worker":
			if !strings.Contains(strings.Join(command.Args, " "), "try-link") {
				return core.CommandOutput{}, errors.New("missing try-link")
			}
			err := TryLinkWindowsWorkerWithSweep(directory, digest, filepath.Join(directory, "root", "hel.exe"), "", nil)
			if errors.Is(err, ErrWindowsStoreBusy) {
				return core.CommandOutput{Status: WindowsStoreBusyExitCode}, nil
			}
			return core.CommandOutput{}, err
		default:
			return core.CommandOutput{}, fmt.Errorf("unexpected command %q", command.Purpose)
		}
	}}
	result := make(chan error, 1)
	go func() {
		result <- installWindowsWorkerBinaryMode(executor, ssh, locator, "", source, `root\hel.exe`, false)
	}()
	select {
	case err := <-result:
		if !errors.Is(err, ErrWindowsWorkerNeedsPreparation) {
			t.Fatalf("error=%v", err)
		}
	case <-time.After(time.Second):
		if err := os.WriteFile(filepath.Join(directory, "release"), []byte("release"), 0600); err != nil {
			t.Fatal(err)
		}
		err := <-result
		t.Fatalf("link waited for the store lock: %v", err)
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
					return core.CommandOutput{}, RemoveWindowsWorkerPin(storePath, pin)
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

func TestWindowsPromotionAndCollection(t *testing.T) {
	base := t.TempDir()
	store := filepath.Join(base, "store")
	root := filepath.Join(base, "root", "hel.exe")
	old := filepath.Join(store, strings.Repeat("a", 64), "hel.exe")
	next := filepath.Join(store, strings.Repeat("b", 64), "hel.exe")
	for _, p := range []string{old, next, root} {
		if err := os.MkdirAll(filepath.Dir(p), 0700); err != nil {
			t.Fatal(err)
		}
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(exe)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(old, data, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(next, []byte("new image"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(old, root); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(root)
	cmd.Env = append(os.Environ(), "MJ_STORE_HELPER=1")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = cmd.Process.Kill(); _ = cmd.Wait() }()
	time.Sleep(time.Second)
	prepared := filepath.Join(base, "root", "hel.prepared")
	if err := os.Link(next, prepared); err != nil {
		t.Fatal(err)
	}
	// A prepared link pins the new image even if staging preceded admission.
	if err := collectWindowsWorkers(store, time.Now().Add(25*time.Hour)); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(next); err != nil {
		t.Fatalf("prepared image collected: %v", err)
	}
	if err := promoteWindowsWorker(prepared, root); err != nil {
		t.Fatal(err)
	}
	rootInfo, err := os.Stat(root)
	if err != nil {
		t.Fatal(err)
	}
	nextInfo, err := os.Stat(next)
	if err != nil {
		t.Fatal(err)
	}
	if !os.SameFile(rootInfo, nextInfo) {
		t.Fatal("promoted root is not linked to store")
	}
	if err := os.Link(next, prepared); err != nil {
		t.Fatal(err)
	}
	if err := promoteWindowsWorker(prepared, root); err != nil {
		t.Fatalf("repeat promotion: %v", err)
	}
	got, err := os.ReadFile(root)
	if err != nil || string(got) != "new image" {
		t.Fatalf("root: %q %v", got, err)
	}
	got, err = os.ReadFile(old)
	if err != nil || !bytes.Equal(got, data) {
		t.Fatalf("old image changed: %v", err)
	}
	future := time.Now().Add(25 * time.Hour)
	if err := collectWindowsWorkers(store, future); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(old); err != nil {
		t.Fatalf("running image collected: %v", err)
	}
	if err := cmd.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	if err := cmd.Wait(); err == nil {
		t.Fatal("helper unexpectedly succeeded")
	}
	if err := collectWindowsWorkers(store, future); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(old); !os.IsNotExist(err) {
		t.Fatalf("old image remains: %v", err)
	}
	if err := os.Remove(root); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(root, []byte("copy"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(next, prepared); err != nil {
		t.Fatal(err)
	}
	if err := promoteWindowsWorker(prepared, root); err == nil || !strings.Contains(err.Error(), "destroy and recreate") {
		t.Fatalf("copied root: %v", err)
	}
}

func TestWindowsStoreLock(t *testing.T) {
	base := t.TempDir()
	store := filepath.Join(base, "store")
	digest := fmt.Sprintf("%x", sha256.Sum256([]byte("worker")))
	entry := filepath.Join(store, digest, "hel.exe")
	root := filepath.Join(base, "hel.exe")
	if err := os.MkdirAll(filepath.Dir(entry), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(entry, []byte("worker"), 0700); err != nil {
		t.Fatal(err)
	}
	// Publish and link under one lock while collection removes old, unlinked images.
	errs := make(chan error, 2)
	go func() {
		for range 100 {
			upload := filepath.Join(base, "upload")
			if err := os.WriteFile(upload, []byte("worker"), 0700); err != nil {
				errs <- err
				return
			}
			err := PublishAndLinkWindowsWorker(store, upload, digest, root)
			if err != nil {
				errs <- err
				return
			}
			count, err := windowsLinkCount(root)
			if err != nil {
				errs <- err
				return
			}
			if count < 2 {
				errs <- fmt.Errorf("root is the only link")
				return
			}
			if err := os.Remove(root); err != nil {
				errs <- err
				return
			}
		}
		errs <- nil
	}()
	go func() {
		for range 100 {
			if err := collectWindowsWorkers(store, time.Now().Add(25*time.Hour)); err != nil {
				errs <- err
				return
			}
		}
		errs <- nil
	}()
	for range 2 {
		if err := <-errs; err != nil {
			t.Fatal(err)
		}
	}
}

func TestWindowsPromotionLongPath(t *testing.T) {
	base := t.TempDir()
	for range 5 {
		base = filepath.Join(base, strings.Repeat("longpath", 8))
	}
	store := filepath.Join(base, "store")
	old := filepath.Join(store, strings.Repeat("a", 64), "hel.exe")
	next := filepath.Join(store, strings.Repeat("b", 64), "hel.exe")
	root := filepath.Join(base, "root", "hel.exe")
	prepared := filepath.Join(base, "root", "hel.prepared")
	for _, p := range []string{old, next, root} {
		if err := os.MkdirAll(filepath.Dir(p), 0700); err != nil {
			t.Fatal(err)
		}
	}
	for _, p := range []string{old, next} {
		if err := os.WriteFile(p, []byte(p), 0600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Link(old, root); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(next, prepared); err != nil {
		t.Fatal(err)
	}
	if count, err := windowsLinkCount(root); err != nil || count != 2 {
		t.Fatalf("link count %d: %v", count, err)
	}
	if err := promoteWindowsWorker(prepared, root); err != nil {
		t.Fatal(err)
	}
	if err := collectWindowsWorkers(store, time.Now().Add(25*time.Hour)); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(old); !os.IsNotExist(err) {
		t.Fatalf("old image remains: %v", err)
	}
	if _, err := os.Stat(next); err != nil {
		t.Fatal(err)
	}
}

func TestWindowsStoreRepairAndUploadCollection(t *testing.T) {
	base := t.TempDir()
	store := filepath.Join(base, "store")
	data := []byte("verified worker")
	digest := fmt.Sprintf("%x", sha256.Sum256(data))
	entry := filepath.Join(store, digest, "hel.exe")
	uploadDir := filepath.Join(store, ".upload-fresh")
	upload := filepath.Join(uploadDir, "hel.exe")
	root := filepath.Join(base, "root", "hel.exe")
	for _, dir := range []string{filepath.Dir(entry), uploadDir} {
		if err := os.MkdirAll(dir, 0700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(entry, []byte("corrupt"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(upload, []byte("wrong"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := PublishAndLinkWindowsWorker(store, upload, digest, root); err == nil {
		t.Fatal("accepted mismatched upload")
	}
	if err := os.WriteFile(upload, data, 0600); err != nil {
		t.Fatal(err)
	}
	if err := PublishAndLinkWindowsWorker(store, upload, digest, root); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(entry)
	if err != nil || !bytes.Equal(got, data) {
		t.Fatalf("repair: %q %v", got, err)
	}
	fresh := filepath.Join(store, ".upload-other")
	stale := filepath.Join(store, ".upload-stale")
	for _, dir := range []string{fresh, stale} {
		if err := os.MkdirAll(dir, 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "hel.exe"), data, 0600); err != nil {
			t.Fatal(err)
		}
	}
	old := time.Now().Add(-25 * time.Hour)
	if err := os.Chtimes(filepath.Join(fresh, "hel.exe"), old, old); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(stale, old, old); err != nil {
		t.Fatal(err)
	}
	if err := collectWindowsWorkers(store, time.Now()); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(fresh, "hel.exe")); err != nil {
		t.Fatalf("fresh upload removed: %v", err)
	}
	if _, err := os.Stat(stale); !os.IsNotExist(err) {
		t.Fatalf("stale upload remains: %v", err)
	}
}

func TestWindowsStoreRetiresDamagedLinkedImageAndRetries(t *testing.T) {
	base := t.TempDir()
	store := filepath.Join(base, "store")
	data := []byte("verified")
	digest := fmt.Sprintf("%x", sha256.Sum256(data))
	entry := filepath.Join(store, digest, "hel.exe")
	oldRoot := filepath.Join(base, "old", "hel.exe")
	newRoot := filepath.Join(base, "new", "hel.exe")
	upload := filepath.Join(base, "upload.exe")
	for _, p := range []string{entry, oldRoot, newRoot} {
		if err := os.MkdirAll(filepath.Dir(p), 0700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(entry, []byte("damaged"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(entry, oldRoot); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(upload, data, 0600); err != nil {
		t.Fatal(err)
	}
	if err := PublishAndLinkWindowsWorker(store, upload, digest, newRoot); err != nil {
		t.Fatal(err)
	}
	if err := PublishAndLinkWindowsWorker(store, upload, digest, newRoot); err != nil {
		t.Fatalf("retry after upload moved: %v", err)
	}
	retired, err := filepath.Glob(filepath.Join(store, ".retired-*"))
	if err != nil || len(retired) != 1 {
		t.Fatalf("retired %v: %v", retired, err)
	}
	if err := collectWindowsWorkers(store, time.Now().Add(25*time.Hour)); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(retired[0]); err != nil {
		t.Fatalf("retired linked image collected: %v", err)
	}
	if err := PublishAndLinkWindowsWorker(store, upload, digest, oldRoot); err != nil {
		t.Fatalf("replace old root: %v", err)
	}
	now := time.Now().Add(25 * time.Hour)
	if err := collectWindowsWorkers(store, now); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(retired[0]); !os.IsNotExist(err) {
		t.Fatalf("retired entry remains after unlink: %v", err)
	}
	for _, root := range []string{oldRoot, newRoot} {
		got, err := os.ReadFile(root)
		if err != nil || !bytes.Equal(got, data) {
			t.Fatalf("root %q: %q %v", root, got, err)
		}
	}
}

func TestWindowsStorePublishesRunningUpload(t *testing.T) {
	base := t.TempDir()
	store := filepath.Join(base, "store")
	upload := filepath.Join(store, ".upload-running", "hel.exe")
	root := filepath.Join(base, "root", "hel.exe")
	if err := os.MkdirAll(filepath.Dir(upload), 0700); err != nil {
		t.Fatal(err)
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(exe)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(upload, data, 0700); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(upload)
	cmd.Env = append(os.Environ(), "MJ_STORE_HELPER=1")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = cmd.Process.Kill(); _ = cmd.Wait() }()
	time.Sleep(time.Second)
	digest := fmt.Sprintf("%x", sha256.Sum256(data))
	if err := PublishAndLinkWindowsWorker(store, upload, digest, root); err != nil {
		t.Fatal(err)
	}
	entry := filepath.Join(store, digest, "hel.exe")
	a, err := os.Stat(entry)
	if err != nil {
		t.Fatal(err)
	}
	b, err := os.Stat(root)
	if err != nil {
		t.Fatal(err)
	}
	if !os.SameFile(a, b) {
		t.Fatal("root does not link published executable")
	}
	if err := cmd.Process.Kill(); err != nil {
		t.Fatalf("upload process exited: %v", err)
	}
	if err := cmd.Wait(); err == nil {
		t.Fatal("upload helper unexpectedly succeeded")
	}
}

func TestWindowsRemoveRunningPin(t *testing.T) {
	base := t.TempDir()
	store := filepath.Join(base, "store")
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(exe)
	if err != nil {
		t.Fatal(err)
	}
	digest := fmt.Sprintf("%x", sha256.Sum256(data))
	entry := filepath.Join(store, digest, "hel.exe")
	pin := filepath.Join(base, "pins", "pin.exe")
	for _, p := range []string{entry, pin} {
		if err := os.MkdirAll(filepath.Dir(p), 0700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(entry, data, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(entry, pin); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(pin)
	cmd.Env = append(os.Environ(), "MJ_STORE_HELPER=1")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = cmd.Process.Kill(); _ = cmd.Wait() }()
	time.Sleep(time.Second)
	if err := RemoveWindowsWorkerPin(store, pin); err != nil {
		t.Fatal(err)
	}
	if err := RemoveWindowsWorkerPin(store, pin); err != nil {
		t.Fatal(err)
	}
	if err := collectWindowsWorkers(store, time.Now().Add(25*time.Hour)); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(entry); err != nil {
		t.Fatalf("running entry removed: %v", err)
	}
}

func TestWindowsStoreReclaimsInterruptedLinkInPinDirectory(t *testing.T) {
	base := t.TempDir()
	store := filepath.Join(base, "store")
	pins := filepath.Join(base, "external-pins")
	data := []byte("verified worker")
	digest := fmt.Sprintf("%x", sha256.Sum256(data))
	entry := filepath.Join(store, digest, "hel.exe")
	for _, d := range []string{filepath.Dir(entry), pins} {
		if err := os.MkdirAll(d, 0700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(entry, data, 0600); err != nil {
		t.Fatal(err)
	}
	stale := filepath.Join(pins, ".hel-link-crashed")
	if err := os.Link(entry, stale); err != nil {
		t.Fatal(err)
	}
	pin := filepath.Join(pins, "pin.exe")
	if err := LinkWindowsWorker(store, digest, pin); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(stale); !os.IsNotExist(err) {
		t.Fatalf("stale link remains: %v", err)
	}
	count, err := windowsLinkCount(entry)
	if err != nil || count != 2 {
		t.Fatalf("links = %d: %v", count, err)
	}
}

func TestWindowsPromotionReinstallsMissingRoot(t *testing.T) {
	dir := t.TempDir()
	entry := filepath.Join(dir, "store.exe")
	staged := filepath.Join(dir, "hel.prepared.exe")
	root := filepath.Join(dir, "hel.exe")
	if err := os.WriteFile(entry, []byte("worker"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(entry, staged); err != nil {
		t.Fatal(err)
	}
	if err := promoteWindowsWorker(staged, root); err != nil {
		t.Fatal(err)
	}
	a, err := os.Stat(entry)
	if err != nil {
		t.Fatal(err)
	}
	b, err := os.Stat(root)
	if err != nil || !os.SameFile(a, b) {
		t.Fatalf("root not linked: %v", err)
	}
}

func TestWindowsPublishSweepsOnlyUnownedStaging(t *testing.T) {
	base := t.TempDir()
	store := filepath.Join(base, "store")
	root := filepath.Join(base, "root")
	if err := os.MkdirAll(root, 0700); err != nil {
		t.Fatal(err)
	}
	upload := filepath.Join(base, "upload.exe")
	data := []byte("worker")
	if err := os.WriteFile(upload, data, 0600); err != nil {
		t.Fatal(err)
	}
	digest := fmt.Sprintf("%x", sha256.Sum256(data))
	live := "hel.prepared-live.exe"
	stale := "hel.prepared-stale.exe"
	temp := ".hel-link-crashed"
	for _, name := range []string{live, stale, temp} {
		if err := os.WriteFile(filepath.Join(root, name), []byte(name), 0600); err != nil {
			t.Fatal(err)
		}
	}
	dest := filepath.Join(root, "hel.prepared-new.exe")
	if err := PublishAndLinkWindowsWorkerWithSweep(store, upload, digest, dest, root, []string{live, filepath.Base(dest)}); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{live, filepath.Base(dest)} {
		if _, err := os.Stat(filepath.Join(root, name)); err != nil {
			t.Fatalf("live %s: %v", name, err)
		}
	}
	for _, name := range []string{stale, temp} {
		if _, err := os.Stat(filepath.Join(root, name)); !os.IsNotExist(err) {
			t.Fatalf("stale %s remains: %v", name, err)
		}
	}
}

func TestWindowsEnsureRefreshesRunningImageTime(t *testing.T) {
	base := t.TempDir()
	store := filepath.Join(base, "store")
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(exe)
	if err != nil {
		t.Fatal(err)
	}
	digest := fmt.Sprintf("%x", sha256.Sum256(data))
	entry := filepath.Join(store, digest, "hel.exe")
	root := filepath.Join(base, "root.exe")
	if err := os.MkdirAll(filepath.Dir(entry), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(entry, data, 0700); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-25 * time.Hour)
	if err := os.Chtimes(entry, old, old); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(entry, root); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(root)
	cmd.Env = append(os.Environ(), "MJ_STORE_HELPER=1")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = cmd.Process.Kill(); _ = cmd.Wait() }()
	time.Sleep(time.Second)
	before := time.Now().Add(-time.Second)
	if err := EnsureWindowsStoreEntry(store, digest); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(entry)
	if err != nil || info.ModTime().Before(before) {
		t.Fatalf("entry time %v: %v", info, err)
	}
	if err := cmd.Process.Kill(); err != nil {
		t.Fatalf("running image exited: %v", err)
	}
}
