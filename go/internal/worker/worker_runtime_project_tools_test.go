// Port of the tests in mj-worker/src/worker_runtime/project_tools.rs.
//
// These fixtures use shell scripts and Unix process groups.

//go:build unix

package worker

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/BrokkAi/acp-go/jsonvalue"

	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/harnessinstall"
)

func TestFailingProjectRecipeRecordsNoticeAndContinuesPreparation(t *testing.T) {
	root := t.TempDir()
	checkout := filepath.Join(root, "checkout")
	bin := filepath.Join(root, "bin")
	for _, directory := range []string{checkout, bin} {
		if err := os.MkdirAll(directory, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(checkout, "mise.toml"), []byte("[tools]\nmissing = '1'\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	mise := filepath.Join(bin, "mise")
	// More than 64KB catches pipe truncation/deadlocks; both streams belong
	// in the log even when installation exits unsuccessfully.
	if err := os.WriteFile(mise, []byte("#!/bin/sh\n/usr/bin/head -c 131072 /dev/zero\nprintf 'recipe failed\\n' >&2\nexit 42\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	relay := preparationTestRelay(t, root)
	status := async.NewWatchCell(preparationSnapshot{})
	config := launchConfig(root)
	if config.Environment == nil {
		config.Environment = map[string]string{}
	}
	config.Environment["PATH"] = bin
	config.Environment["MISE_DATA_DIR"] = filepath.Join(root, "mise")
	// A recipe that cannot be read is left for mise to report. Only one that
	// does not answer refuses the launch.
	reads := launchPreparationReads()
	reads.readFile = func(string) ([]byte, error) { return nil, os.ErrPermission }
	_, install, err := prepareProjectTools(context.Background(), root, []string{checkout}, &config, map[string]string{}, status, relay, reads)
	if err != nil {
		t.Fatal(err)
	}
	// mise failing its status commands falls back to naming the recipe
	// files; the installation then runs after preparation returns.
	if install == nil {
		t.Fatal("installation planned")
	}
	install.run(context.Background(), root, relay)
	relay.Write(func(guard *DurableRelay) {

		payload, err := guard.DrainMailbox("PostToolBatch", nil)
		if err != nil {
			t.Fatal(err)
		}
		drained, ok := payload.(core.RelayResponsePayloadMailboxDrained)
		if !ok || drained.Text == nil {
			t.Fatalf("drain returned another payload: %#v", payload)
		}
		text := *drained.Text
		if drained.Count != 2 {
			t.Fatalf("%d items: %s", drained.Count, text)
		}
		started := strings.Index(text, "being installed in the background")
		finished := strings.Index(text, "did not finish")
		if started < 0 || finished < 0 || started >= finished {
			t.Fatal(text)
		}
		if !strings.Contains(text, "mise.toml") || !strings.Contains(text, "second message") {
			t.Fatal(text)
		}
		if !strings.Contains(text, "42") || !strings.Contains(text, "project-tools.log") || !strings.Contains(text, "rerun `mise install`") {
			t.Fatal(text)
		}
		events, err := guard.EventsAfter(0, core.RelayEventGenesisDigest)
		if err != nil {
			t.Fatal(err)
		}
		var notices []string
		for _, event := range events {
			if notice, ok := event.Observation.(core.RelayObservationNotice); ok {
				notices = append(notices, notice.Message)
			}
		}
		if len(notices) != 2 {
			t.Fatalf("notices %#v", notices)
		}
		found := false
		for _, message := range notices {
			found = found || (strings.Contains(message, "mise install") && strings.Contains(message, "42") && strings.Contains(message, "project-tools.log"))
		}
		if !found {
			t.Fatalf("notices %#v", notices)
		}
		log, err := os.ReadFile(filepath.Join(root, projectToolsLogFile))
		if err != nil {
			t.Fatal(err)
		}
		if len(log) <= 262144 {
			t.Fatalf("the log holds %d bytes", len(log))
		}
		if !strings.Contains(string(log), "recipe failed") {
			t.Fatal("the log lacks the recipe's stderr")
		}
	})
}

// Hard-won: review of 562a30751: an image whose tools were current skipped `mise install`, and with it a changed postinstall hook.
func TestPostinstallHookRunsUnlessTheImageWasBuiltFromThisRecipe(t *testing.T) {
	checkout := t.TempDir()
	baked := t.TempDir()
	recipe := "[tools]\nnode = \"24\"\n[hooks]\npostinstall = \"npx playwright@1.62.1 install\"\n"
	write := func(path, body string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(body), 0o666); err != nil {
			t.Fatal(err)
		}
	}
	pending := func(baked string) *string {
		t.Helper()
		read := func(directory string) projectRecipe {
			recipe, err := readProjectRecipe(context.Background(), directory, launchPreparationReads(), func(string) {})
			if err != nil {
				t.Fatal(err)
			}
			return recipe
		}
		hook, err := pendingPostinstallHook(read(checkout), func() (projectRecipe, error) { return read(baked), nil })
		if err != nil {
			t.Fatal(err)
		}
		return hook
	}
	isHook := func(hook *string, expected string) bool {
		return hook != nil && *hook == expected
	}
	write(filepath.Join(checkout, "mise.toml"), recipe)
	write(filepath.Join(checkout, ".nvmrc"), "24\n")
	write(filepath.Join(baked, "mise.toml"), recipe)
	// Same hook, but the image lacks a recipe file the checkout has.
	if hook := pending(baked); !isHook(hook, "mise.toml") {
		t.Fatalf("hook = %v", hook)
	}
	write(filepath.Join(baked, ".nvmrc"), "24\n")
	if hook := pending(baked); hook != nil {
		t.Fatalf("hook = %v", *hook)
	}
	write(filepath.Join(checkout, "mise.toml"), strings.ReplaceAll(recipe, "1.62.1", "1.63.0"))
	if hook := pending(baked); !isHook(hook, "mise.toml") {
		t.Fatalf("hook = %v", hook)
	}
	if hook := pending(filepath.Join(baked, "absent")); !isHook(hook, "mise.toml") {
		t.Fatalf("hook = %v", hook)
	}
}

// Hard-won: review of a045f704a: a version mismatch was not counted, so a recipe pinning a package the image has at another version skipped `apply`.
func TestPackageVersionMismatchesNeedApplyExceptForAnyVersion(t *testing.T) {
	// Output of mise 2026.11.9 on Ubuntu noble.
	status, err := jsonvalue.Parse([]byte(`{"apt": {"available": true, "packages": [
            {"package": "curl", "requested_version": "latest", "desired_state": "present",
             "state": "installed", "installed_version": "8.5.0-2ubuntu10.16"},
            {"package": "git", "requested_version": "1:2.30.0-1", "desired_state": "present",
             "state": "version_mismatch", "installed_version": "1:2.43.0-1ubuntu7.4"},
            {"package": "cowsay", "requested_version": "latest", "desired_state": "present",
             "state": "missing", "installed_version": ""},
            {"package": "make", "requested_version": "*", "desired_state": "present",
             "state": "version_mismatch", "installed_version": "4.3-4.1build2"}
        ]}}`))
	if err != nil {
		t.Fatal(err)
	}
	if got := unsatisfiedPackages(status); !slices.Equal(got, []string{"apt:git=1:2.30.0-1", "apt:cowsay"}) {
		t.Fatalf("unsatisfied = %q", got)
	}
}

// Hard-won: review of b0f32d6: restoring the mise shims put them ahead of the build-cache launchers, bypassing mbx for mise-installed cmake.
func TestBuildCacheLaunchersStayAheadOfProjectShims(t *testing.T) {
	environment := map[string]string{
		"PATH":              "/managed-node/bin:/worker/bin:/wrap:/usr/bin",
		"MJ_BUILD_TOOL_BIN": "/wrap",
		"MJ_GITHUB_CLI_BIN": "/worker/bin",
		"MBX_SHIMS_DIR":     "/worker/mbx-shims",
		"MISE_DATA_DIR":     "/data",
	}
	if err := projectToolsApplyEnvironment(environment, []string{"/workspace/repo"}, nil); err != nil {
		t.Fatal(err)
	}
	if got := environment["PATH"]; got != "/wrap:/worker/bin:/data/shims:/managed-node/bin:/usr/bin" {
		t.Fatalf("PATH = %s", got)
	}
}

// stuckMiseVariable makes this test binary a mise that does not end when it is
// killed, as one that a stalled file system holds: a process outside its group
// keeps its output open. Its value is the directory for both process IDs.
const stuckMiseVariable = "MJ_TEST_STUCK_MISE"

func init() {
	directory := os.Getenv(stuckMiseVariable)
	if directory == "" {
		return
	}
	name := "holder.pid"
	if os.Getenv(stuckMiseVariable+"_HOLDER") == "" {
		name = "mise.pid"
		holder := exec.Command(os.Args[0])
		holder.Env = append(os.Environ(), stuckMiseVariable+"_HOLDER=1")
		holder.Stdout, holder.Stderr = os.Stdout, os.Stderr
		holder.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
		if err := holder.Start(); err != nil {
			os.Exit(1)
		}
		for !fileExists(filepath.Join(directory, "holder.pid")) {
			time.Sleep(time.Millisecond)
		}
	}
	path := filepath.Join(directory, name)
	if os.WriteFile(path+".new", []byte(strconv.Itoa(os.Getpid())), 0o600) != nil || os.Rename(path+".new", path) != nil {
		os.Exit(1)
	}
	time.Sleep(2 * ioTimeout)
	os.Exit(1)
}

func fileExists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

// projectToolsStart is a worker start's project tools step for a checkout with
// a recipe, run by a preparation that holds the gate.
type projectToolsStart struct {
	root, checkout, recipe string
	// others are further checkouts, asked after the first.
	others []string
	relay  *RelayCell
	config core.WorkerLaunchConfig
	reads  harnessPreparationReads
}

// newProjectToolsStart uses a mise that records its arguments and working
// directory and then runs script.
func newProjectToolsStart(t *testing.T, script string) *projectToolsStart {
	t.Helper()
	root := t.TempDir()
	start := &projectToolsStart{root: root, checkout: filepath.Join(root, "checkout"), reads: launchPreparationReads()}
	start.recipe = filepath.Join(start.checkout, "mise.toml")
	bin := filepath.Join(root, "bin")
	for _, directory := range []string{start.checkout, bin} {
		if err := os.MkdirAll(directory, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(start.recipe, []byte("[hooks]\npostinstall = 'true'\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	script = fmt.Sprintf("#!/bin/sh\nprintf '%%s %%s\\n' \"$(pwd)\" \"$*\" >> '%s/mise.calls'\n%s\n", root, script)
	if err := os.WriteFile(filepath.Join(bin, "mise"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	start.relay = preparationTestRelay(t, root)
	start.config = launchConfig(root)
	start.config.Environment = map[string]string{"PATH": bin + ":/usr/bin:/bin", "MISE_DATA_DIR": filepath.Join(root, "mise")}
	return start
}

func TestProjectToolsRespectLaunchExclusions(t *testing.T) {
	start := newProjectToolsStart(t, `
if [ "$2" = install ] && [ "$#" = 2 ]; then
    env > "${1#--cd=}/postinstall.env"
fi
echo '{}'`)
	start.config.NoGithubCredentials = true
	start.config.ExcludedEnvironment = []string{"PRIVATE_SETTING"}
	base := map[string]string{
		"PRIVATE_SETTING": "private", "GH_TOKEN": "host", "GITHUB_TOKEN": "host",
		"GH_ENTERPRISE_TOKEN": "host", "GITHUB_ENTERPRISE_TOKEN": "host", "GIT_SSH_COMMAND": "host",
		"GIT_CONFIG_COUNT": "1", "GIT_CONFIG_KEY_0": "credential.helper", "GIT_CONFIG_VALUE_0": "host",
	}
	session := map[string]string{
		"GIT_CONFIG_GLOBAL":     filepath.Join(start.root, "gitconfig"),
		"GIT_CONFIG_PARAMETERS": sessionGitConfigParameters(start.root),
	}
	maps.Copy(start.config.Environment, session)
	_, install, err := prepareProjectTools(t.Context(), start.root, []string{start.checkout}, &start.config, base,
		async.NewWatchCell(preparationSnapshot{}), start.relay, start.reads)
	if err != nil || install == nil {
		t.Fatalf("expected postinstall, planned=%v err=%v", install != nil, err)
	}
	install.run(t.Context(), start.root, start.relay)
	data, err := os.ReadFile(filepath.Join(start.checkout, "postinstall.env"))
	if err != nil {
		t.Fatal(err)
	}
	hook := make(map[string]string)
	for line := range strings.SplitSeq(string(data), "\n") {
		if key, value, ok := strings.Cut(line, "="); ok {
			hook[key] = value
		}
	}
	for name, environment := range map[string]map[string]string{"postinstall": hook, "launch": start.config.Environment} {
		for key := range base {
			if _, ok := environment[key]; ok {
				t.Errorf("%s restored %s", name, key)
			}
		}
		for key, want := range session {
			if environment[key] != want {
				t.Errorf("%s lost session %s", name, key)
			}
		}
	}
}

// stuckMise is the script of a mise that outlives its kill.
func stuckMise(t *testing.T) string {
	t.Helper()
	program, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	return fmt.Sprintf("%s=\"${0%%/*}\" exec '%s'", stuckMiseVariable, program)
}

func (s *projectToolsStart) run(t *testing.T, ctx context.Context) (*projectToolsInstall, error) {
	t.Helper()
	writer, refusal := tryAcquirePreparationWriter(s.relay.preparationWriter, "worker startup")
	if refusal != nil {
		t.Fatal(refusal.Message)
	}
	defer writer.release()
	var install *projectToolsInstall
	err := preparationWriterTrack(ctx, writer, func(ctx context.Context) error {
		var err error
		_, install, err = prepareProjectTools(ctx, s.root, append([]string{s.checkout}, s.others...), &s.config, nil,
			async.NewWatchCell(preparationSnapshot{}), s.relay, s.reads)
		return err
	})
	return install, err
}

// checkGateIsFree checks that the worker's stop does not wait for what the
// preparation left behind.
func (s *projectToolsStart) checkGateIsFree(t *testing.T) {
	t.Helper()
	select {
	case <-s.relay.preparationWriter.close():
	case <-time.After(ioTimeout):
		t.Error("the preparation gate is still held")
	}
}

// checkRefused checks that the launch was refused over the recipe, and that no
// notice says the session continues.
func (s *projectToolsStart) checkRefused(t *testing.T, install *projectToolsInstall, err error) {
	t.Helper()
	if install != nil || err == nil || !strings.Contains(err.Error(), s.recipe) || !strings.Contains(err.Error(), "did not respond") {
		t.Fatalf("install = %v, error = %v, want a refusal that names %s", install, err, s.recipe)
	}
	if fileExists(filepath.Join(s.root, projectToolsLogFile)) {
		if log, err := os.ReadFile(filepath.Join(s.root, projectToolsLogFile)); err != nil || strings.Contains(string(log), "will continue") {
			t.Errorf("the refused launch says it continues: %s (%v)", log, err)
		}
	}
}

// checkMiseWasKilled checks that the stuck mise is gone while the process that
// holds its output still runs, then ends that one.
func (s *projectToolsStart) checkMiseWasKilled(t *testing.T) {
	t.Helper()
	pid := func(name string) int {
		contents, err := os.ReadFile(filepath.Join(s.root, "bin", name))
		if err != nil {
			t.Fatal(err)
		}
		pid, err := strconv.Atoi(string(contents))
		if err != nil {
			t.Fatal(err)
		}
		return pid
	}
	holder := pid("holder.pid")
	defer syscall.Kill(holder, syscall.SIGKILL) //nolint:errcheck // the test's own process
	if err := syscall.Kill(holder, 0); err != nil {
		t.Errorf("nothing held mise's output any more: %v", err)
	}
	mise := pid("mise.pid")
	for deadline := time.Now().Add(ioTimeout); !errors.Is(syscall.Kill(mise, 0), syscall.ESRCH); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the abandoned mise still runs")
		}
	}
}

// A recipe file that cannot be checked, before any other was found, leaves it
// unknown whether the checkout has a recipe. The user is told, and a reload
// keeps the environment as it was, also when a later recipe file exists.
func TestAReloadReportsARecipeFileItCannotCheck(t *testing.T) {
	t.Parallel()
	start := newProjectToolsStart(t, "echo '{}'")
	if err := os.WriteFile(filepath.Join(start.checkout, "mise.lock"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	start.reads.stat = func(path string) (os.FileInfo, error) {
		if path == start.recipe {
			return nil, syscall.ELOOP
		}
		return os.Stat(path)
	}
	before := maps.Clone(start.config.Environment)
	// A reload has no preparation status.
	applied, install, err := prepareProjectTools(context.Background(), start.root, []string{start.checkout}, &start.config, nil, nil, start.relay, start.reads)
	if applied || install != nil || err != nil {
		t.Fatalf("applied = %t, install = %+v, error = %v, want a reload that goes on without project tools", applied, install, err)
	}
	if !maps.Equal(start.config.Environment, before) {
		t.Errorf("environment = %v, want it unchanged: %v", start.config.Environment, before)
	}
	if notices := journaledNotices(start.relay); len(notices) != 1 || !strings.Contains(notices[0], start.recipe) {
		t.Errorf("notices = %q, want one that names %s", notices, start.recipe)
	}
}

// A checkout that stops answering during a worker start refuses the launch and
// leaves the preparation gate free while the read is still stuck (#2346).
func TestAStalledRecipeReadRefusesTheWorkerStart(t *testing.T) {
	t.Parallel()
	for _, contentsOnly := range []bool{false, true} {
		t.Run(fmt.Sprintf("contents only %t", contentsOnly), func(t *testing.T) {
			t.Parallel()
			start := newProjectToolsStart(t, "echo '{}'")
			stalled := newStalledRead(t, start.recipe)
			stalled.contentsOnly = contentsOnly
			start.reads = stalled.reads()
			start.reads.workspaceTimeout = 2 * time.Second
			install, err := start.run(t, context.Background())
			start.checkRefused(t, install, err)
			stalled.finish(t, start.relay.preparationWriter)
		})
	}
}

// A mise status command that neither answers nor ends when it is killed holds
// nothing. What the checkout is missing stays unknown, so nothing is installed
// there, where an installation could get stuck too, and the user and the agent
// are told. Other checkouts still get their tools. If the stuck checkout's
// recipe does not answer any more either, the launch is refused (#2346).
func TestAStuckMiseStatusCommandHoldsNothing(t *testing.T) {
	t.Parallel()
	for _, checkoutStalls := range []bool{false, true} {
		t.Run(fmt.Sprintf("checkout stalls %t", checkoutStalls), func(t *testing.T) {
			t.Parallel()
			start := newProjectToolsStart(t, `case "$*" in
*/other\ ls\ *) echo '{"node":[{"installed":false,"requested_version":"24"}]}'; exit;;
*/broken\ install\ --dry-run) echo 'bad recipe' >&2; exit 42;;
*/other\ *|*/broken\ *) echo '{}'; exit;;
esac
`+stuckMise(t))
			other, broken := filepath.Join(start.root, "other"), filepath.Join(start.root, "broken")
			start.others = []string{other, broken}
			for _, checkout := range start.others {
				if err := os.Mkdir(checkout, 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(checkout, "mise.toml"), []byte("[tools]\nnode = '24'\n"), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			// A log that cannot be written must not decide anything.
			logPath := filepath.Join(start.root, projectToolsLogFile)
			if err := os.Mkdir(logPath, 0o755); err != nil {
				t.Fatal(err)
			}
			// Long enough for the stuck mise to start.
			start.reads.workspaceTimeout = 10 * time.Second
			stalled := newStalledRead(t, start.recipe)
			if checkoutStalls {
				started := filepath.Join(start.root, "bin", "mise.pid")
				start.reads.readFile = func(path string) ([]byte, error) {
					if fileExists(started) {
						defer stalled.ended()
						stalled.wait(path)
					}
					return os.ReadFile(path)
				}
			}
			install, err := start.run(t, context.Background())
			if err := os.Remove(logPath); err != nil {
				t.Fatal(err)
			}
			if checkoutStalls {
				start.checkRefused(t, install, err)
				stalled.finish(t, start.relay.preparationWriter)
				start.checkMiseWasKilled(t)
				return
			}
			if err != nil || install == nil || len(install.missing) != 2 || install.missing[0].root != other ||
				!slices.Equal(install.missing[0].tools, []string{"node@24"}) ||
				install.missing[1].root != broken || install.missing[1].statusFailure == nil {
				t.Fatalf("install = %+v, error = %v, want node@24 in %s and whatever %s declares", install, err, other, broken)
			}
			start.checkGateIsFree(t)
			start.checkMiseWasKilled(t)
			install.run(context.Background(), start.root, start.relay)
			calls, err := os.ReadFile(filepath.Join(start.root, "mise.calls"))
			if err != nil {
				t.Fatal(err)
			}
			// The worker must not change to a checkout to start mise: that
			// blocks every later command it starts.
			var first []string
			for _, call := range strings.Split(strings.TrimSpace(string(calls)), "\n") {
				if !strings.HasPrefix(call, "/ --cd=") {
					t.Errorf("mise was not started in /: %s", call)
				}
				if strings.Contains(call, "--cd="+start.checkout+" ") {
					first = append(first, call)
				}
			}
			if want := []string{"/ --cd=" + start.checkout + " install --dry-run"}; !slices.Equal(first, want) {
				t.Errorf("mise calls in the stuck checkout = %q, want %q", first, want)
			}
			for _, checkout := range start.others {
				if !strings.Contains(string(calls), "/ --cd="+checkout+" install\n") {
					t.Errorf("mise calls = %q, want an installation in %s", calls, checkout)
				}
			}
			if log, err := os.ReadFile(logPath); err != nil || !strings.Contains(string(log), "missing in "+broken+": mise install --dry-run failed: exit status: 42: bad recipe") {
				t.Errorf("log = %s (%v), want why the status command failed", log, err)
			}
			start.relay.Write(func(guard *DurableRelay) {
				events, err := guard.EventsAfter(0, core.RelayEventGenesisDigest)
				if err != nil {
					t.Fatal(err)
				}
				var notices []core.RelayObservationNotice
				for _, event := range events {
					if notice, ok := event.Observation.(core.RelayObservationNotice); ok {
						notices = append(notices, notice)
					}
				}
				if len(notices) != 1 || notices[0].Words == nil || !strings.Contains(notices[0].Message, "did not answer in time in "+start.checkout) {
					t.Errorf("notices = %+v, want one about the stuck checkout", notices)
				}
				payload, err := guard.DrainMailbox("PostToolBatch", nil)
				if err != nil {
					t.Fatal(err)
				}
				drained, ok := payload.(core.RelayResponsePayloadMailboxDrained)
				if !ok || drained.Text == nil || drained.Count != 3 || !strings.Contains(*drained.Text, "missing in "+start.checkout+", so nothing is being installed there") {
					t.Errorf("agent messages = %#v, want the skipped checkout, the start and the end", payload)
				}
			})
		})
	}
}

// The image's own recipe only tells whether the image already ran a postinstall
// hook. It is read once, and only for a checkout that has a hook and needs
// nothing else. When it does not answer or cannot be read, the hooks run, and
// the start and the other checkouts go on (#2346).
func TestTheImageRecipeNeverStopsAStart(t *testing.T) {
	t.Parallel()
	imageRecipe := filepath.Join(harnessinstall.ImageRecipeDir, "mise.toml")
	for _, test := range []struct {
		name  string
		hook  bool
		reads int32
		stat  func(stalled *stalledRead) error
	}{
		{"no hook", false, 0, func(stalled *stalledRead) error { stalled.wait(imageRecipe); return nil }},
		{"hooks and an image that stalls", true, 1, func(stalled *stalledRead) error { stalled.wait(imageRecipe); return nil }},
		{"hooks and an unreadable image", true, 1, func(*stalledRead) error { return os.ErrPermission }},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			start := newProjectToolsStart(t, `case "$*" in */needs-node\ ls\ *) echo '{"node":[{"installed":false,"requested_version":"24"}]}';; *) echo '{}';; esac`)
			// The third checkout has a hook too, but is installed anyway.
			second, needsNode := filepath.Join(start.root, "second"), filepath.Join(start.root, "needs-node")
			start.others = []string{second, needsNode}
			if err := os.CopyFS(needsNode, os.DirFS(start.checkout)); err != nil {
				t.Fatal(err)
			}
			if !test.hook {
				if err := os.WriteFile(start.recipe, []byte("[tools]\n"), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			if err := os.CopyFS(second, os.DirFS(start.checkout)); err != nil {
				t.Fatal(err)
			}
			start.reads.workspaceTimeout = 10 * time.Second
			stalled := newStalledRead(t, imageRecipe)
			var reads atomic.Int32
			start.reads.stat = func(path string) (os.FileInfo, error) {
				if path == imageRecipe {
					reads.Add(1)
					if err := test.stat(stalled); err != nil {
						return nil, err
					}
				}
				return os.Stat(path)
			}
			install, err := start.run(t, context.Background())
			if err != nil || install == nil {
				t.Fatalf("install = %+v, error = %v, want a planned installation", install, err)
			}
			start.checkGateIsFree(t)
			var planned []string
			for _, missing := range install.missing {
				planned = append(planned, fmt.Sprintf("%s %q hook %t", filepath.Base(missing.root), missing.tools, missing.hook != nil))
			}
			want := []string{`needs-node ["node@24"] hook false`}
			if test.hook {
				want = append([]string{"checkout [] hook true", "second [] hook true"}, want...)
			}
			if !slices.Equal(planned, want) {
				t.Errorf("planned %q, want %q", planned, want)
			}
			if got := reads.Load(); got != test.reads {
				t.Errorf("the image's recipe was read %d times, want %d", got, test.reads)
			}
		})
	}
}

// A recipe edited while mise answers decides whether a postinstall hook must
// run, when mise finds nothing missing. An edit that is only half written costs
// no other checkout its tools (#2428).
func TestARecipeEditedWhileMiseAnswersDecidesTheHook(t *testing.T) {
	t.Parallel()
	const noHook, hook = "[tools]\n", "[hooks]\npostinstall = 'old'\n"
	for _, test := range []struct {
		name string
		// before is the recipe at the first read, which the image was built from.
		before, file, edited string
		planned              []string
		imageReads           int32
	}{
		{"added in a new file", noHook, ".mise.toml", "[hooks]\npostinstall = 'new'\n", []string{".mise.toml hook of [mise.toml .mise.toml]"}, 1},
		{"changed", hook, "mise.toml", "[hooks]\npostinstall = 'new'\n", []string{"mise.toml hook of [mise.toml]"}, 1},
		{"removed", hook, "mise.toml", noHook, nil, 0},
		{"half written", hook, "mise.toml", "[hoo", []string{"unknown of [mise.toml]"}, 0},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			start := newProjectToolsStart(t, `case "$*" in
*/needs-node\ ls\ *) echo '{"node":[{"installed":false,"requested_version":"24"}]}'; exit;;
*/checkout\ bootstrap\ packages\ status\ *) cp "${0%/*}/edited" "${0%/*}/../checkout/`+test.file+`";;
esac
echo '{}'`)
			needsNode, image := filepath.Join(start.root, "needs-node"), filepath.Join(start.root, "image")
			start.others = []string{needsNode}
			for _, directory := range []string{needsNode, image} {
				if err := os.Mkdir(directory, 0o755); err != nil {
					t.Fatal(err)
				}
			}
			for path, contents := range map[string]string{
				start.recipe:                               test.before,
				filepath.Join(image, "mise.toml"):          test.before,
				filepath.Join(needsNode, "mise.toml"):      "[tools]\nnode = '24'\n",
				filepath.Join(start.root, "bin", "edited"): test.edited,
			} {
				if err := os.WriteFile(path, []byte(contents), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			var imageReads atomic.Int32
			onDisk := func(path string) string {
				if name, ok := strings.CutPrefix(path, harnessinstall.ImageRecipeDir); ok {
					return image + name
				}
				return path
			}
			start.reads.stat = func(path string) (os.FileInfo, error) {
				if path == filepath.Join(harnessinstall.ImageRecipeDir, "mise.toml") {
					imageReads.Add(1)
				}
				return os.Stat(onDisk(path))
			}
			start.reads.readFile = func(path string) ([]byte, error) { return os.ReadFile(onDisk(path)) }
			install, err := start.run(t, context.Background())
			if err != nil || install == nil {
				t.Fatalf("install = %+v, error = %v, want a planned installation", install, err)
			}
			var planned []string
			for _, missing := range install.missing {
				what := strings.Join(missing.tools, " ")
				if missing.hook != nil {
					what = *missing.hook + " hook"
				} else if missing.statusFailure != nil {
					what = "unknown"
				}
				planned = append(planned, fmt.Sprintf("%s of %v", what, missing.files))
			}
			if want := append(slices.Clone(test.planned), "node@24 of [mise.toml]"); !slices.Equal(planned, want) {
				t.Errorf("planned %q, want %q", planned, want)
			}
			if got := imageReads.Load(); got != test.imageReads {
				t.Errorf("the image's recipe was read %d times, want %d", got, test.imageReads)
			}
			if notices := journaledNotices(start.relay); len(notices) != 0 {
				t.Errorf("notices = %q, want none", notices)
			}
		})
	}
}

// A checkout that stops answering after mise found nothing missing there
// refuses the start and leaves the preparation gate free (#2428).
func TestACheckoutThatStallsAfterMiseAnsweredRefusesTheStart(t *testing.T) {
	t.Parallel()
	start := newProjectToolsStart(t, `case "$*" in *\ bootstrap\ packages\ status\ *) : > "${0%/*}/answered";; esac
echo '{}'`)
	answered := filepath.Join(start.root, "bin", "answered")
	stalled := newStalledRead(t, start.recipe)
	// Long enough for mise to answer.
	start.reads.workspaceTimeout = 10 * time.Second
	start.reads.readFile = func(path string) ([]byte, error) {
		if fileExists(answered) {
			defer stalled.ended()
			stalled.wait(path)
		}
		return os.ReadFile(path)
	}
	install, err := start.run(t, context.Background())
	start.checkRefused(t, install, err)
	stalled.finish(t, start.relay.preparationWriter)
}

// Cancelling a worker start during a stuck status command ends the preparation
// at once, frees the gate and kills the command (#2346).
func TestCancellingAStuckMiseStatusCommandEndsThePreparation(t *testing.T) {
	t.Parallel()
	start := newProjectToolsStart(t, stuckMise(t))
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		for !fileExists(filepath.Join(start.root, "bin", "mise.pid")) && ctx.Err() == nil {
			time.Sleep(time.Millisecond)
		}
		cancel()
	}()
	ended := make(chan error, 1)
	go func() {
		_, err := start.run(t, ctx)
		ended <- err
	}()
	select {
	case err := <-ended:
		if err == nil || !strings.Contains(err.Error(), "cancel") {
			t.Errorf("error = %v, want the step's cancellation", err)
		}
	case <-time.After(ioTimeout):
		t.Fatal("the cancelled preparation waits for mise")
	}
	start.checkGateIsFree(t)
	start.checkMiseWasKilled(t)
}
