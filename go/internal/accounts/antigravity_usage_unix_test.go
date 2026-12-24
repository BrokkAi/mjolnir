//go:build unix

package accounts

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// antigravityOwnerVariable makes this test binary the daemon that the test
// kills. Its value is the test's directory.
const antigravityOwnerVariable = "MJ_TEST_ANTIGRAVITY_QUOTA_OWNER"

// Nothing a quota check started outlives the check, however it ends: agy
// finishes, the check is cancelled, or the daemon is killed. The agy here and
// its child ignore the polite signals, and the child keeps no output pipe open.
func TestNothingAnAntigravityQuotaCheckStartedOutlivesIt(t *testing.T) {
	if root := os.Getenv(antigravityOwnerVariable); root != "" {
		_, err := queryFakeAntigravity(context.Background(), root)
		t.Fatalf("the check ended before its owner was killed: %v", err)
	}

	t.Run("agy finishes", func(t *testing.T) {
		usage, err := filepath.Abs(filepath.Join("testdata", "tests", "fixtures", "antigravity-usage.json"))
		if err != nil {
			t.Fatal(err)
		}
		root := installFakeAntigravity(t, "cat '"+usage+"'")
		t.Setenv("MJ_DATA_DIR", filepath.Join(root, "data"))
		windows, err := queryFakeAntigravity(t.Context(), root)
		if err != nil || windows == 0 {
			t.Fatalf("windows = %d, error = %v", windows, err)
		}
		startedByAntigravityCheck(t, root).expectGone(t)
	})

	t.Run("the check is cancelled", func(t *testing.T) {
		root := installFakeAntigravity(t, "wait")
		t.Setenv("MJ_DATA_DIR", filepath.Join(root, "data"))
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		ended := make(chan error, 1)
		go func() {
			_, err := queryFakeAntigravity(ctx, root)
			ended <- err
		}()
		started := startedByAntigravityCheck(t, root)
		started.expectRunning(t)
		cancel()
		select {
		case err := <-ended:
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("error = %v", err)
			}
		case <-time.After(30 * time.Second):
			t.Fatal("the cancelled check did not end")
		}
		started.expectGone(t)
	})

	// Hard-won: #2272: agy kept running on a staged login after a daemon crash.
	t.Run("the daemon is killed", func(t *testing.T) {
		root := installFakeAntigravity(t, "wait")
		self, err := os.Executable()
		if err != nil {
			t.Fatal(err)
		}
		owner := exec.Command(self, "-test.run=^TestNothingAnAntigravityQuotaCheckStartedOutlivesIt$")
		owner.Env = append(os.Environ(), antigravityOwnerVariable+"="+root, "MJ_DATA_DIR="+filepath.Join(root, "data"))
		if err := owner.Start(); err != nil {
			t.Fatal(err)
		}
		defer func() {
			_ = owner.Process.Kill()
			_ = owner.Wait()
		}()
		started := startedByAntigravityCheck(t, root)
		started.expectRunning(t)

		// The next daemon keeps a staged login while a process names it.
		staged, err := os.ReadDir(filepath.Join(root, "data", "staging"))
		if err != nil || len(staged) != 1 {
			t.Fatalf("staged = %v, error = %v", staged, err)
		}
		arguments, err := exec.Command("ps", "-ww", "-o", "args=", "-p", strconv.Itoa(started["group leader"])).Output()
		if err != nil || !strings.Contains(string(arguments), filepath.Join("staging", staged[0].Name())) {
			t.Errorf("%q does not name the staged login %s: %v", arguments, staged[0].Name(), err)
		}

		if err := owner.Process.Kill(); err != nil {
			t.Fatal(err)
		}
		started.expectGone(t)
	})
}

// installFakeAntigravity makes a managed agy that starts a child, reports both
// and then runs end. It returns the directory that queryFakeAntigravity takes.
func installFakeAntigravity(t *testing.T, end string) string {
	t.Helper()
	root := t.TempDir()
	const kind = core.HarnessKindAntigravity
	install := core.ManagedHarnessInstallDir(antigravityTestCacheRoot(root), kind)
	entrypoint := filepath.Join(install, filepath.FromSlash(core.Pin(kind).CLIEntrypoint))
	marker := core.HarnessAuthenticationMarker(kind, filepath.Join(root, "home"))
	for _, directory := range []string{filepath.Dir(entrypoint), filepath.Dir(marker)} {
		if err := os.MkdirAll(directory, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	started := filepath.Join(root, "started")
	core.InstallFakeCommand(filepath.Dir(entrypoint), filepath.Base(entrypoint), fmt.Sprintf(`#!/bin/sh
trap '' TERM HUP INT
sleep 300 >/dev/null 2>&1 &
echo "$$ $! $(ps -o pgid= -p $$)" > '%[1]s.new'
mv '%[1]s.new' '%[1]s'
%[2]s
`, started, end))
	manifest, err := json.Marshal(core.ManagedHarnessManifestForHarness(kind))
	if err != nil {
		t.Fatal(err)
	}
	for path, contents := range map[string][]byte{
		filepath.Join(install, core.ManifestFile): manifest,
		filepath.Join(install, core.LeaseFile):    nil,
		marker:                                    []byte(`{"token":{"access_token":"a","refresh_token":"r","expiry":"2099-01-01T00:00:00Z"}}`),
	} {
		if err := os.WriteFile(path, contents, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return root
}

func antigravityTestCacheRoot(root string) string {
	cache, err := core.ManagedHarnessCacheRoot(antigravityTestEnvironment(root))
	if err != nil {
		panic(err)
	}
	return cache
}

func antigravityTestEnvironment(root string) map[string]string {
	return map[string]string{"XDG_CACHE_HOME": filepath.Join(root, "cache"), "PATH": "/usr/bin:/bin"}
}

func queryFakeAntigravity(ctx context.Context, root string) (int, error) {
	windows, err := AntigravityUsageQuery(ctx, filepath.Join(root, "home"), antigravityTestEnvironment(root))
	return len(windows), err
}

// antigravityCheckProcesses is the process IDs of a check by what they are.
type antigravityCheckProcesses map[string]int

// startedByAntigravityCheck waits for the fake agy's report.
func startedByAntigravityCheck(t *testing.T, root string) antigravityCheckProcesses {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for {
		report, err := os.ReadFile(filepath.Join(root, "started"))
		if err == nil {
			var agy, child, leader int
			if _, err := fmt.Sscan(string(report), &agy, &child, &leader); err != nil {
				t.Fatalf("report %q: %v", report, err)
			}
			processes := antigravityCheckProcesses{"agy": agy, "agy's child": child, "group leader": leader}
			t.Cleanup(func() {
				for _, pid := range processes {
					if processRuns(pid) {
						_ = syscall.Kill(pid, syscall.SIGKILL)
					}
				}
			})
			return processes
		}
		if !time.Now().Before(deadline) {
			t.Fatal("agy never started")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func (p antigravityCheckProcesses) expectRunning(t *testing.T) {
	t.Helper()
	for name, pid := range p {
		if !processRuns(pid) {
			t.Fatalf("%s %d is not running", name, pid)
		}
	}
}

// expectGone waits for each process: a signalled one can take a moment to end.
func (p antigravityCheckProcesses) expectGone(t *testing.T) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for name, pid := range p {
		for processRuns(pid) {
			if !time.Now().Before(deadline) {
				t.Fatalf("%s %d outlived the quota check: %v", name, pid, p)
			}
			time.Sleep(10 * time.Millisecond)
		}
	}
}

// processRuns is whether pid exists and is not a zombie: whoever inherits an
// orphan may be slow to reap it.
func processRuns(pid int) bool {
	state, err := exec.Command("ps", "-o", "stat=", "-p", strconv.Itoa(pid)).Output()
	return err == nil && !strings.HasPrefix(strings.TrimSpace(string(state)), "Z")
}
