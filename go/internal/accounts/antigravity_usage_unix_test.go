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
// finishes, the check is cancelled, or the daemon is killed. In each case the
// guard, whose arguments name the staged login for the next daemon, ends last.
// The agy here and its children ignore the polite signals, and the children
// keep starting processes that write to the staged home.
func TestNothingAnAntigravityQuotaCheckStartedOutlivesIt(t *testing.T) {
	if root := os.Getenv(antigravityOwnerVariable); root != "" {
		_, err := queryFakeAntigravity(context.Background(), root)
		t.Fatalf("the check ended before its owner was killed: %v", err)
	}
	// Whether a process ends too late depends on timing, so each case repeats.
	const rounds = 8

	t.Run("agy finishes", func(t *testing.T) {
		usage, err := filepath.Abs(filepath.Join("testdata", "tests", "fixtures", "antigravity-usage.json"))
		if err != nil {
			t.Fatal(err)
		}
		for range rounds {
			root := installFakeAntigravity(t, "cat "+core.PosixQuote(usage))
			t.Setenv("MJ_DATA_DIR", filepath.Join(root, "data"))
			windows, err := queryFakeAntigravity(t.Context(), root)
			if err != nil || windows == 0 {
				t.Fatalf("windows = %d, error = %v", windows, err)
			}
			startedByAntigravityCheck(t, root).expectGone(t)
			expectNothingStaged(t, root)
		}
	})

	t.Run("the check is cancelled", func(t *testing.T) {
		for range rounds {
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
			expectNothingStaged(t, root)
		}
	})

	t.Run("the daemon is killed", func(t *testing.T) {
		self, err := os.Executable()
		if err != nil {
			t.Fatal(err)
		}
		for range rounds {
			root := installFakeAntigravity(t, "wait")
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
			staged, err := os.ReadDir(filepath.Join(root, "data", "staging"))
			if err != nil || len(staged) != 1 {
				t.Fatalf("staged = %v, error = %v", staged, err)
			}
			arguments, err := exec.Command("ps", "-ww", "-o", "args=", "-p", strconv.Itoa(started.guard)).Output()
			if err != nil || !strings.Contains(string(arguments), filepath.Join("staging", staged[0].Name())) {
				t.Fatalf("%q does not name the staged login %s: %v", arguments, staged[0].Name(), err)
			}

			if err := owner.Process.Kill(); err != nil {
				t.Fatal(err)
			}
			deadline := time.Now().Add(30 * time.Second)
			for processRuns(started.guard) {
				if !time.Now().Before(deadline) {
					t.Fatalf("the guard outlived the daemon: %+v", started)
				}
			}
			started.expectGone(t)
		}
	})
}

// installFakeAntigravity makes a managed agy that starts children, reports them
// and then runs end. It returns the directory that queryFakeAntigravity takes.
func installFakeAntigravity(t *testing.T, end string) string {
	t.Helper()
	root := t.TempDir()
	started := filepath.Join(root, "started")
	return installFakeAntigravityScript(t, root, fmt.Sprintf(`#!/bin/sh
trap '' TERM HUP INT
started=%s
for name in 1 2 3 4; do
  while :; do mkdir -p "$HOME/busy"; echo login > "$HOME/busy/$name"; done >/dev/null 2>&1 &
done
echo "$PPID $$" > "$started.new"
mv "$started.new" "$started"
%s
`, core.PosixQuote(started), end))
}

// installFakeAntigravityScript installs script under root as the managed agy,
// beside a saved login in root's home, and returns root.
func installFakeAntigravityScript(t *testing.T, root, script string) string {
	t.Helper()
	const kind = core.HarnessKindAntigravity
	install := core.ManagedHarnessInstallDir(antigravityTestCacheRoot(root), kind)
	entrypoint := filepath.Join(install, filepath.FromSlash(core.Pin(kind).CLIEntrypoint))
	marker := core.HarnessAuthenticationMarker(kind, filepath.Join(root, "home"))
	for _, directory := range []string{filepath.Dir(entrypoint), filepath.Dir(marker)} {
		if err := os.MkdirAll(directory, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	core.InstallFakeCommand(filepath.Dir(entrypoint), filepath.Base(entrypoint), script)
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

// The usage probe measures the profile's saved login, so a switch to
// application default credentials or to an LLM gateway, or another Code
// Assist server, in this process's environment or the profile's must not
// reach agy (#2843). The profile's other settings still do.
func TestTheAntigravityUsageProbeRunsWithoutTheDaemonsOrTheProfilesLoginVariables(t *testing.T) {
	names := []string{"AGY_ADC_AUTH", "AGY_LLM_GATEWAY_URL", "CLOUD_CODE_URL", "MJ_TEST_PROFILE_SETTING"}
	usage, err := filepath.Abs(filepath.Join("testdata", "tests", "fixtures", "antigravity-usage.json"))
	if err != nil {
		t.Fatal(err)
	}
	var report, want []string
	for _, name := range names {
		report = append(report, fmt.Sprintf(`%s=${%s-unset}`, name, name))
		want = append(want, name+"=unset")
	}
	want[len(want)-1] = "MJ_TEST_PROFILE_SETTING=kept"
	for _, from := range []string{"daemon", "profile"} {
		t.Run(from, func(t *testing.T) {
			root := t.TempDir()
			seen := filepath.Join(root, "seen")
			installFakeAntigravityScript(t, root, fmt.Sprintf("#!/bin/sh\nprintf '%%s\\n' \"%s\" > %s\ncat %s\n",
				strings.Join(report, " "), core.PosixQuote(seen), core.PosixQuote(usage)))
			t.Setenv("MJ_DATA_DIR", filepath.Join(root, "data"))
			environment := antigravityTestEnvironment(root)
			environment["MJ_TEST_PROFILE_SETTING"] = "kept"
			for _, name := range names[:len(names)-1] {
				if from == "daemon" {
					t.Setenv(name, "1")
				} else {
					environment[name] = "1"
				}
			}

			if _, err := AntigravityUsageQuery(t.Context(), filepath.Join(root, "home"), environment); err != nil {
				t.Fatal(err)
			}

			got, err := os.ReadFile(seen)
			if err != nil {
				t.Fatalf("the fake agy ran: %v", err)
			}
			if strings.TrimSpace(string(got)) != strings.Join(want, " ") {
				t.Fatalf("agy saw %q", got)
			}
		})
	}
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

// expectNothingStaged checks that no late write brought a staged login back.
func expectNothingStaged(t *testing.T, root string) {
	t.Helper()
	if staged, err := os.ReadDir(filepath.Join(root, "data", "staging")); err != nil || len(staged) != 0 {
		t.Fatalf("staged = %v, error = %v", staged, err)
	}
}

// antigravityCheckProcesses is what a check started.
type antigravityCheckProcesses struct {
	guard int
	// agy leads the process group of itself and its descendants.
	agy int
	// gone is set once the group has ended and its number may be reused.
	gone bool
}

// startedByAntigravityCheck waits for the fake agy's report.
func startedByAntigravityCheck(t *testing.T, root string) *antigravityCheckProcesses {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for {
		report, err := os.ReadFile(filepath.Join(root, "started"))
		if err == nil {
			started := &antigravityCheckProcesses{}
			if _, err := fmt.Sscan(string(report), &started.guard, &started.agy); err != nil {
				t.Fatalf("report %q: %v", report, err)
			}
			t.Cleanup(func() {
				if !started.gone {
					_ = syscall.Kill(-started.agy, syscall.SIGKILL)
				}
			})
			return started
		}
		if !time.Now().Before(deadline) {
			t.Fatal("agy never started")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func (p *antigravityCheckProcesses) expectRunning(t *testing.T) {
	t.Helper()
	if err := syscall.Kill(-p.agy, 0); err != nil || !processRuns(p.guard) {
		t.Fatalf("not everything runs: %+v: %v", p, err)
	}
}

// expectGone does not wait: the guard has ended, so the group has. On Linux
// the guard has also reaped it.
func (p *antigravityCheckProcesses) expectGone(t *testing.T) {
	t.Helper()
	if syscall.Kill(-p.agy, 0) == nil {
		t.Fatalf("a process of agy's group outlived the guard: %+v", p)
	}
	p.gone = true
}

// processRuns is whether pid exists and is not a zombie: whoever inherits an
// orphan may be slow to reap it. It reads /proc where there is one, because ps
// takes longer than a process that was just killed.
func processRuns(pid int) bool {
	if processIsGone(pid) {
		return false
	}
	if stat, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid)); err == nil {
		return !strings.HasPrefix(string(stat[strings.LastIndex(string(stat), ")")+1:]), " Z")
	}
	state, err := exec.Command("ps", "-o", "stat=", "-p", strconv.Itoa(pid)).Output()
	return err == nil && !strings.HasPrefix(strings.TrimSpace(string(state)), "Z")
}
