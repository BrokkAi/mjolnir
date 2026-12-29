// Port of the Linux-only tests in mj-worker-staging/src/worker_binary/tests.rs
// (`#[cfg(target_os = "linux")]`), part 5.

package workerstaging

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// sshContainerHost is an SSH container host that is a directory on this
// machine. Its `ssh` commands run their remote line in a real shell, and its
// `podman` is a script that treats this machine as the container, with
// `/var/lib/hel` standing at `hel`. Every `podman` call is logged.
type sshContainerHost struct {
	hel                string
	home               string
	workerRoot         string
	reviewerConfigRoot string
	hostMbx            string
	log                string
	path               string
	mu                 sync.Mutex
	commands           []core.CommandSpec
}

const fakePodman = `#!/bin/sh
nl='
'
line=podman
for a; do
    case "$a" in *"$nl"*) a='<script>' ;; esac
    line="$line $a"
done
printf '%s\n' "${line# }" | sed 's/^podman //' >> "$FAKE_LOG"
n=$#
while [ "$n" -gt 0 ]; do
    a=$1
    shift
    case "$a" in /var/lib/hel/*) a=$FAKE_HEL/${a#/var/lib/hel/} ;; esac
    set -- "$@" "$a"
    n=$((n - 1))
done
verb=$1
shift
case "$verb" in
    cp) exec cp -- "$1" "${2#*:}" ;;
    exec)
        while :; do
            case "$1" in
                -i) shift ;;
                --user) shift 2 ;;
                *) break ;;
            esac
        done
        shift
        HOME=$FAKE_HOME exec "$@"
        ;;
    *) echo "fake podman: unexpected $verb" >&2; exit 97 ;;
esac
`

func newSSHContainerHost(t *testing.T, mbxVersion string) *sshContainerHost {
	t.Helper()
	root := t.TempDir()
	// The fake `podman` is exec'd by the code under test, and its name is
	// looked up on `PATH`. Never exec a file this multi-threaded test just
	// wrote: a concurrent fork keeps it busy (ETXTBSY), and the shell then
	// falls through to the real `podman`.
	fakeBin := filepath.Join(root, "fake-bin")
	if err := os.MkdirAll(fakeBin, 0o777); err != nil {
		t.Fatal(err)
	}
	core.InstallScriptOnlyFake(fakeBin, "podman", fakePodman)
	// The host `mbx` is data: the code under test copies it.
	hostMbx := filepath.Join(root, "host/bin/mbx")
	if err := os.MkdirAll(filepath.Dir(hostMbx), 0o777); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(hostMbx, []byte(fmt.Sprintf("#!/bin/sh\necho 'mbx %s'\n", mbxVersion)), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(hostMbx, 0o755); err != nil {
		t.Fatal(err)
	}
	workerRoot := filepath.Join(root, "hel/workers/0123456789abcdef0123456789abcdef")
	for _, directory := range []string{filepath.Join(workerRoot, "bin"), filepath.Join(root, "home")} {
		if err := os.MkdirAll(directory, 0o777); err != nil {
			t.Fatal(err)
		}
	}
	return &sshContainerHost{
		hel:                filepath.Join(root, "hel"),
		home:               filepath.Join(root, "home"),
		reviewerConfigRoot: filepath.Join(root, "reviewer-xdg"),
		log:                filepath.Join(root, "podman.log"),
		path:               fakeBin + ":/usr/bin:/bin",
		workerRoot:         workerRoot,
		hostMbx:            hostMbx,
	}
}

// stage runs StageSSHContainerMbx. A hostMbx with an empty program means
// this host's own fake mbx.
func (h *sshContainerHost) stage(t *testing.T, configuration string, hostMbx *HostMbx) (SshContainerMbx, error) {
	locator := sshPodmanLocator()
	if hostMbx != nil && hostMbx.Program == "" {
		hostMbx = &HostMbx{Program: h.hostMbx, Version: hostMbx.Version}
	}
	return LiveMbx(h.executor(t), &locator, h.workerRoot, []string{h.reviewerConfigRoot}).StageSSHContainerMbx(configuration, hostMbx)
}

func (h *sshContainerHost) recorded() []core.CommandSpec {
	h.mu.Lock()
	defer h.mu.Unlock()
	return slices.Clone(h.commands)
}

func (h *sshContainerHost) podmanCalls() []string {
	data, _ := os.ReadFile(h.log)
	var calls []string
	for line := range strings.Lines(string(data)) {
		calls = append(calls, strings.TrimSuffix(strings.TrimSuffix(line, "\n"), "\r"))
	}
	return calls
}

func (h *sshContainerHost) stagingFiles(t *testing.T) []string {
	t.Helper()
	entries, err := os.ReadDir(h.workerRoot)
	if err != nil {
		t.Fatal(err)
	}
	files := []string{}
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), ".mbx.mj-") {
			files = append(files, entry.Name())
		}
	}
	return files
}

func (h *sshContainerHost) executor(t *testing.T) *workerTestExecutor {
	return &workerTestExecutor{execute: func(command *core.CommandSpec) (core.CommandOutput, error) {
		h.mu.Lock()
		h.commands = append(h.commands, *command)
		h.mu.Unlock()
		if command.Program != "ssh" {
			t.Errorf("%+v", command)
		}
		shell := core.NewCommandSpec("/bin/sh", []string{"-c", command.Args[len(command.Args)-1]})
		shell.ClearEnv = true
		shell.Env = map[string]string{
			"PATH":      h.path,
			"HOME":      h.home,
			"FAKE_HOME": h.home,
			"FAKE_HEL":  h.hel,
			"FAKE_LOG":  h.log,
		}
		if input, ok := command.SensitiveStdin(); ok {
			shell = shell.WithSensitiveStdin(slices.Clone(input))
		}
		return core.ProcessExecutor{}.Execute(&shell)
	}}
}

const mbxPolicy = "# secret-policy-marker\n[gc]\nmax_total_size = '50GB'\n\n"

func TestAnSSHContainerStagesItsPolicyAndMbxInOneHostCommand(t *testing.T) {
	host := newSSHContainerHost(t, "1.30.0")
	installed, err := host.stage(t, mbxPolicy, &HostMbx{Version: "1.30.0"})
	if err != nil {
		t.Fatal(err)
	}

	published := filepath.Join(host.workerRoot, "mbx")
	if want := (SshContainerMbx{Kind: SshContainerMbxInstalled, Installed: published}); installed != want {
		t.Fatalf("got %+v, want %+v", installed, want)
	}
	// One round trip, and the policy rode its stdin rather than its arguments.
	commands := host.recorded()
	if len(commands) != 1 {
		t.Fatalf("%+v", commands)
	}
	if input, ok := commands[0].SensitiveStdin(); !ok || !bytes.Equal(input, []byte(mbxPolicy)) {
		t.Fatalf("stdin = %q, %v", input, ok)
	}
	for _, argument := range commands[0].Args {
		if strings.Contains(argument, "secret-policy-marker") {
			t.Fatalf("%q", commands[0].Args)
		}
	}

	snapshot := filepath.Join(host.hel, "mbx-config/config.toml")
	if got := readFixture(t, snapshot); got != mbxPolicy {
		t.Fatal(got)
	}
	if mode := statMode(t, snapshot); mode != 0o600 {
		t.Fatalf("%o", mode)
	}
	for _, link := range []string{
		filepath.Join(host.home, ".config/mbx/config.toml"),
		filepath.Join(host.reviewerConfigRoot, "mbx/config.toml"),
	} {
		target, err := os.Readlink(link)
		if err != nil {
			t.Fatal(err)
		}
		if target != snapshot {
			t.Fatalf("%s -> %s", link, target)
		}
	}
	if mode := statMode(t, published); mode != 0o755 {
		t.Fatalf("%o", mode)
	}
	for _, name := range []string{"cargo", "mbx"} {
		launcher := readFixture(t, filepath.Join(host.workerRoot, "bin", name))
		if !strings.Contains(launcher, "# mjolnir-mbx-shim") {
			t.Fatal(launcher)
		}
		if !strings.Contains(launcher, fmt.Sprintf("exec '%s' \"$@\"", published)) {
			t.Fatal(launcher)
		}
	}
	if files := host.stagingFiles(t); len(files) != 0 {
		t.Fatalf("%q", files)
	}
	// The executable is copied, checked, and only then published.
	calls := host.podmanCalls()
	position := func(needle string) int {
		t.Helper()
		index := slices.IndexFunc(calls, func(call string) bool { return strings.Contains(call, needle) })
		if index < 0 {
			t.Fatalf("no podman call with %q: %q", needle, calls)
		}
		return index
	}
	if position("cp ") >= position("--version") {
		t.Fatalf("%q", calls)
	}
	if position("--version") >= position("mv -f --") {
		t.Fatalf("%q", calls)
	}
}

func TestALegacyPrivateMbxKeepsItsExecutableAndOnlyGetsThePolicyLink(t *testing.T) {
	host := newSSHContainerHost(t, "1.30.0")
	legacy := filepath.Join(host.workerRoot, "bin/mbx")
	writeFixture(t, legacy, []byte("legacy copied mbx executable"))

	result, err := host.stage(t, mbxPolicy, &HostMbx{Version: "1.30.0"})
	if err != nil {
		t.Fatal(err)
	}

	if result != (SshContainerMbx{Kind: SshContainerMbxLegacy}) {
		t.Fatalf("%+v", result)
	}
	if got := readFixture(t, legacy); got != "legacy copied mbx executable" {
		t.Fatal(got)
	}
	if _, err := os.Stat(filepath.Join(host.workerRoot, "mbx")); !os.IsNotExist(err) {
		t.Fatalf("published: %v", err)
	}
	snapshot := filepath.Join(host.hel, "mbx-config/config.toml")
	if got := readFixture(t, snapshot); got != mbxPolicy {
		t.Fatal(got)
	}
	target, err := os.Readlink(filepath.Join(host.home, ".config/mbx/config.toml"))
	if err != nil {
		t.Fatal(err)
	}
	if target != snapshot {
		t.Fatal(target)
	}
	for _, call := range host.podmanCalls() {
		if strings.HasPrefix(call, "cp ") {
			t.Fatalf("no executable was copied: %q", host.podmanCalls())
		}
	}
}

func TestAHostWithoutMbxStillStagesThePolicyAndReportsItMissing(t *testing.T) {
	host := newSSHContainerHost(t, "1.30.0")

	result, err := host.stage(t, mbxPolicy, nil)
	if err != nil {
		t.Fatal(err)
	}

	if result != (SshContainerMbx{Kind: SshContainerMbxHostMbxUnavailable}) {
		t.Fatalf("%+v", result)
	}
	if got := readFixture(t, filepath.Join(host.hel, "mbx-config/config.toml")); got != mbxPolicy {
		t.Fatal(got)
	}
	if _, err := os.Stat(filepath.Join(host.workerRoot, "mbx")); !os.IsNotExist(err) {
		t.Fatalf("published: %v", err)
	}
	for _, call := range host.podmanCalls() {
		if strings.HasPrefix(call, "cp ") {
			t.Fatalf("%q", host.podmanCalls())
		}
	}
}

func TestAStagedMbxOfAnotherVersionFailsVisiblyAndLeavesNoFileBehind(t *testing.T) {
	host := newSSHContainerHost(t, "1.30.0")

	_, err := host.stage(t, mbxPolicy, &HostMbx{Version: "1.31.0"})
	if err == nil {
		t.Fatal("a mismatched mbx was staged")
	}

	message := err.Error()
	if !strings.Contains(message, "verify the staged mbx inside the session container failed") {
		t.Fatal(message)
	}
	if !strings.Contains(message, "the container reports mbx 1.30.0, but the staged binary is mbx 1.31.0") {
		t.Fatal(message)
	}
	if _, err := os.Stat(filepath.Join(host.workerRoot, "mbx")); !os.IsNotExist(err) {
		t.Fatalf("never published: %v", err)
	}
	if files := host.stagingFiles(t); len(files) != 0 {
		t.Fatalf("the staging file was removed: %q", files)
	}
	if _, err := os.Stat(filepath.Join(host.workerRoot, "bin/cargo")); !os.IsNotExist(err) {
		t.Fatalf("no launchers: %v", err)
	}
	for _, call := range host.podmanCalls() {
		if strings.Contains(call, "mv -f --") {
			t.Fatalf("%q", host.podmanCalls())
		}
	}
}

func TestAFailedCopyNamesItsStepAndTheHostsOwnExecutableIsUntouched(t *testing.T) {
	host := newSSHContainerHost(t, "1.30.0")

	_, err := host.stage(t, mbxPolicy, &HostMbx{Program: "/nonexistent/host/mbx", Version: "1.30.0"})
	if err == nil {
		t.Fatal("a missing host mbx was staged")
	}

	if message := err.Error(); !strings.Contains(message, "copy the host mbx into the session container failed") {
		t.Fatal(message)
	}
	if files := host.stagingFiles(t); len(files) != 0 {
		t.Fatalf("%q", files)
	}
	if _, err := os.Stat(host.hostMbx); err != nil {
		t.Fatal(err)
	}
}

// statMode is a file's permission bits (Rust `metadata(path).permissions().mode() & 0o777`).
func statMode(t *testing.T, path string) os.FileMode {
	t.Helper()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	return info.Mode().Perm()
}

func (host *sshContainerHost) files(t *testing.T) []string {
	var paths []string
	err := filepath.WalkDir(host.hel, func(path string, _ os.DirEntry, err error) error {
		paths = append(paths, path)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return paths
}

func TestSSHContainerFirstPublisherKeepsSharedMbxPolicy(t *testing.T) {
	for _, tc := range []struct {
		winner   string
		mismatch bool
	}{
		{"A", false}, {"B", false}, {"A", true}, {"B", true},
		{"live", false}, {"live", true},
	} {
		t.Run(fmt.Sprintf("%s/mismatch=%t", tc.winner, tc.mismatch), func(t *testing.T) {
			host := newSSHContainerHost(t, "1.30.0")
			executor := host.executor(t)
			locator := sshPodmanLocator()
			policy := filepath.Join(host.hel, "mbx-config/config.toml")
			writeFixture(t, policy, []byte("original"))
			roots := map[string]string{
				"A": host.workerRoot,
				"B": filepath.Join(filepath.Dir(host.workerRoot), "fedcba9876543210fedcba9876543210"),
			}
			for _, root := range roots {
				for _, name := range []string{"mbx", "bin/mbx", "bin/cargo"} {
					writeFixture(t, filepath.Join(root, name), []byte("# mjolnir-mbx-shim\nold"))
				}
			}
			before := host.files(t)
			stages := map[string]*PreparedMbx{}
			for _, id := range []string{"A", "B"} {
				if id == "B" && tc.winner == "live" {
					break
				}
				root := roots[id]
				p, err := NewPreparedMbx(executor, &locator, filepath.Base(root), root, []string{filepath.Join(host.reviewerConfigRoot, id)})
				if err != nil {
					t.Fatal(err)
				}
				stages[id] = p
				binary := &HostMbx{Program: host.hostMbx, Version: "1.30.0"}
				mismatch := tc.mismatch && tc.winner != id
				if mismatch {
					binary.Version = "1.31.0"
				}
				_, err = p.StageSSHContainerMbx(id, binary)
				if mismatch {
					if err == nil || !strings.Contains(err.Error(), sshMbxStepPurposes[5]+" failed") {
						t.Fatalf("expected version mismatch, got %v", err)
					}
				} else if err != nil {
					t.Fatal(err)
				}
			}
			want := tc.winner
			order := []string{"A", "B"}
			switch want {
			case "B":
				slices.Reverse(order)
			case "live":
				if _, err := host.stage(t, want, nil); err != nil {
					t.Fatal(err)
				}
				order = []string{"A"}
			}
			for _, id := range order {
				p := stages[id]
				err := p.Publish(executor)
				p.Close()
				if err != nil {
					t.Fatal(err)
				}
				if !tc.mismatch || id == want {
					if got := readFixture(t, filepath.Join(roots[id], "mbx")); got != readFixture(t, host.hostMbx) {
						t.Fatalf("%s failed to publish its executable", id)
					}
				}
				link := filepath.Join(host.reviewerConfigRoot, id, "mbx/config.toml")
				if target, err := os.Readlink(link); err != nil || target != policy {
					t.Fatalf("%s -> %q, %v", link, target, err)
				}
				for _, path := range []string{link, filepath.Join(host.home, ".config/mbx/config.toml")} {
					if got := readFixture(t, path); got != want {
						t.Fatalf("after %s published, %s read %q, want %q", id, path, got, want)
					}
				}
			}
			if got := host.files(t); !slices.Equal(got, before) {
				t.Fatalf("unexpected files after close: %q, want %q", got, before)
			}
		})
	}
}

func TestSSHContainerReplacementKeepsMbxPrivateUntilPublish(t *testing.T) {
	for _, scheme := range []string{"managed", "legacy", "missing", "mismatch", "policy failure"} {
		t.Run(scheme, func(t *testing.T) {
			host := newSSHContainerHost(t, "1.30.0")
			executor := host.executor(t)
			locator := sshPodmanLocator()
			policy := filepath.Join(host.hel, "mbx-config/config.toml")
			published := filepath.Join(host.workerRoot, "mbx")
			mbx := filepath.Join(host.workerRoot, "bin/mbx")
			cargo := filepath.Join(host.workerRoot, "bin/cargo")
			old := map[string]string{policy: "old policy", mbx: "legacy executable"}
			want := SshContainerMbxLegacy
			if scheme != "legacy" {
				old[published] = "old executable"
				old[mbx] = "# mjolnir-mbx-shim\nold mbx"
				old[cargo] = "# mjolnir-mbx-shim\nold cargo"
				want = SshContainerMbxInstalled
			}
			for path, body := range old {
				writeFixture(t, path, []byte(body))
			}
			links := []string{filepath.Join(host.home, ".config/mbx/config.toml"), filepath.Join(host.reviewerConfigRoot, "mbx/config.toml")}
			// Start with a different, valid link so even an early relink is visible.
			previous := filepath.Join(host.hel, "previous.toml")
			writeFixture(t, previous, []byte(old[policy]))
			for _, link := range links {
				makeFixtureDir(t, filepath.Dir(link))
				if err := os.Symlink(previous, link); err != nil {
					t.Fatal(err)
				}
			}
			checkLive := func() {
				t.Helper()
				for path, body := range old {
					if got := readFixture(t, path); got != body {
						t.Fatalf("%s changed before publish: %q", path, got)
					}
				}
				for _, link := range links {
					if target, err := os.Readlink(link); err != nil || target != previous {
						t.Fatalf("%s before publish: %q, %v", link, target, err)
					}
				}
			}
			binary := &HostMbx{Program: host.hostMbx, Version: "1.30.0"}
			var failedStep string
			switch scheme {
			case "missing":
				binary = nil
				want = SshContainerMbxHostMbxUnavailable
			case "mismatch":
				binary.Version = "1.31.0"
				failedStep = sshMbxStepPurposes[5]
			case "policy failure":
				failedStep = sshMbxStepPurposes[0]
			}
			prepare := func(config string) *PreparedMbx {
				t.Helper()
				start := len(host.recorded())
				p, err := NewPreparedMbx(executor, &locator, filepath.Base(host.workerRoot), host.workerRoot, []string{host.reviewerConfigRoot})
				if err != nil {
					t.Fatal(err)
				}
				if scheme == "policy failure" {
					// Block creation of the private worker directory in step 0.
					writeFixture(t, p.root(), []byte("blocked"))
				}
				result, err := p.StageSSHContainerMbx(config, binary)
				if failedStep != "" {
					if err == nil || !strings.Contains(err.Error(), failedStep+" failed") {
						t.Fatalf("expected %s failure, got %v", failedStep, err)
					}
				} else if err != nil || result.Kind != want {
					t.Fatalf("prepare: %+v, %v", result, err)
				}
				commands := host.recorded()[start:]
				if len(commands) != 2 || commands[0].Purpose != "remove stale private mbx staging" ||
					commands[1].Purpose != "stage the session mbx in the container" {
					t.Fatalf("expected one cleanup and one payload SSH command, got %+v", commands)
				}
				checkLive()
				return p
			}

			before := host.files(t)
			accepted := prepare(mbxPolicy)
			kept := host.files(t)
			rejected := prepare("rejected policy")
			rejected.Close()
			checkLive()
			if got := host.files(t); !slices.Equal(got, kept) {
				t.Fatalf("reject changed staging files: %q, want %q", got, kept)
			}
			err := accepted.Publish(executor)
			accepted.Close()
			if err != nil {
				t.Fatal(err)
			}
			if got := host.files(t); !slices.Equal(got, before) {
				t.Fatalf("unexpected files after close: %q, want %q", got, before)
			}
			if scheme == "policy failure" {
				checkLive()
				return
			}
			for _, path := range slices.Concat(links, []string{policy}) {
				if got := readFixture(t, path); got != mbxPolicy {
					t.Fatalf("%s: %q", path, got)
				}
			}
			if scheme != "managed" {
				for path, body := range old {
					if path != policy && readFixture(t, path) != body {
						t.Fatalf("policy-only publish changed %s", path)
					}
				}
				return
			}
			if got := readFixture(t, published); got != readFixture(t, host.hostMbx) {
				t.Fatalf("published executable: %q", got)
			}
			for _, path := range []string{cargo, mbx} {
				if got := readFixture(t, path); !strings.Contains(got, fmt.Sprintf("exec '%s' \"$@\"", published)) {
					t.Fatalf("%s: %q", path, got)
				}
			}
		})
	}
}

func TestPreparedMbxSweepsOnlyInterruptedStagesOfItsSession(t *testing.T) {
	host := newSSHContainerHost(t, "1.30.0")
	executor := host.executor(t)
	locator := sshPodmanLocator()
	prepare := func(root string) *PreparedMbx {
		t.Helper()
		p, err := NewPreparedMbx(executor, &locator, filepath.Base(root), root, nil)
		if err != nil {
			t.Fatal(err)
		}
		return p
	}
	stage := func(root string) *PreparedMbx {
		t.Helper()
		makeFixtureDir(t, filepath.Join(root, "bin"))
		p := prepare(root)
		if _, err := p.StageSSHContainerMbx(mbxPolicy, &HostMbx{Program: host.hostMbx, Version: "1.30.0"}); err != nil {
			p.Close()
			t.Fatal(err)
		}
		return p
	}
	paths := func(p *PreparedMbx) []string {
		return []string{p.root(), filepath.Join(host.hel, strings.TrimPrefix(p.policy(), "/var/lib/hel/"))}
	}

	active := stage(host.workerRoot)
	defer active.Close()
	sibling := stage(filepath.Join(filepath.Dir(host.workerRoot), "fedcba9876543210fedcba9876543210"))
	defer sibling.Close()
	abandoned := stage(host.workerRoot)
	abandoned.live.Release() // Simulate losing the daemon before Close.
	for _, path := range paths(abandoned) {
		if info, err := os.Stat(path); err != nil || !info.IsDir() {
			t.Fatalf("missing stage %s: %v", path, err)
		}
	}

	next := prepare(host.workerRoot)
	defer next.Close()
	for _, path := range paths(abandoned) {
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Errorf("expected abandoned stage %s removed, got %v", path, err)
		}
	}
	for _, path := range slices.Concat(paths(active), paths(sibling)) {
		if info, err := os.Stat(path); err != nil || !info.IsDir() {
			t.Errorf("lost live stage %s: %v", path, err)
		}
	}
}

func TestPreparedNitroMbxPublishesShimsWithUnchangedPin(t *testing.T) {
	host := newSSHContainerHost(t, "1.30.0")
	// Route sudo -n <worker> microvm exec through the fixture's local engine.
	core.InstallScriptOnlyFake(filepath.SplitList(host.path)[0], "sudo", `#!/bin/sh
[ "$3" = microvm ] && [ "$4" = exec ] || exit 97
shift 3
exec podman "$@"
`)
	locator := sshPodmanLocator()
	locator.Kind = core.TargetsTargetLocatorSshNitro
	executor := host.executor(t)
	p, err := NewPreparedMbx(executor, &locator, filepath.Base(host.workerRoot), host.workerRoot, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	policy := filepath.Join(host.hel, "mbx-config/config.toml")
	writeFixture(t, policy, []byte(mbxPolicy))
	stable := SessionMbxPath(host.workerRoot)
	staged := SessionMbxPath(p.root())
	makeFixtureDir(t, p.root())
	for _, path := range []string{stable, staged} {
		if err := os.Link(host.hostMbx, path); err != nil {
			t.Fatal(err)
		}
	}
	if err := p.StageShims(); err != nil {
		t.Fatal(err)
	}
	if err := p.Publish(executor); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(staged); !os.IsNotExist(err) {
		t.Fatalf("expected staged pin removed, got %v", err)
	}
	pin, err := os.Stat(host.hostMbx)
	if err != nil {
		t.Fatal(err)
	}
	if live, err := os.Stat(stable); err != nil || !os.SameFile(pin, live) {
		t.Fatalf("live mbx lost its pin: %v", err)
	}
	for _, name := range []string{"cargo", "mbx"} {
		got := readFixture(t, filepath.Join(host.workerRoot, "bin", name))
		if !strings.Contains(got, "\n# mjolnir-mbx-shim\n") || !strings.Contains(got, fmt.Sprintf("exec '%s' \"$@\"", stable)) {
			t.Fatalf("%s shim: %q", name, got)
		}
	}
	if got := readFixture(t, policy); got != mbxPolicy {
		t.Fatalf("Nitro policy changed: %q", got)
	}
}

func TestMbxDirectoryLockWithoutFlock(t *testing.T) {
	for _, fallback := range []string{"perl", "python3"} {
		t.Run(fallback, func(t *testing.T) {
			host := newSSHContainerHost(t, "1.30.0")
			host.path = filepath.SplitList(host.path)[0]
			for _, name := range []string{"env", "sh", "sed", "mkdir", "chmod", "mktemp", "cat", "rm", "ln", fallback} {
				if err := os.Symlink(filepath.Join("/usr/bin", name), filepath.Join(host.path, name)); err != nil {
					t.Fatal(err)
				}
			}
			// Probe a separate open of the shared directory at each rename.
			// Policy writes must conflict (42), home relinks must succeed (0).
			core.InstallScriptOnlyFake(host.path, "mv", `#!/bin/sh
/usr/bin/flock -n -E 42 "$FAKE_HEL/mbx-config" /bin/true
echo "$?" >> "$FAKE_LOG.probes"
exec /usr/bin/mv "$@"
`)
			policy := filepath.Join(host.hel, "mbx-config/config.toml")
			writeFixture(t, policy, []byte("old"))
			before := host.files(t)
			if _, err := host.stage(t, "live", nil); err != nil {
				t.Fatal(err)
			}
			executor := host.executor(t)
			locator := sshPodmanLocator()
			p, err := NewPreparedMbx(executor, &locator, filepath.Base(host.workerRoot), host.workerRoot, []string{host.reviewerConfigRoot})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := p.StageSSHContainerMbx(mbxPolicy, nil); err != nil {
				p.Close()
				t.Fatal(err)
			}
			if got := readFixture(t, policy); got != "live" {
				t.Errorf("before publish: %q", got)
			}
			err = p.Publish(executor)
			p.Close()
			if err != nil {
				t.Fatal(err)
			}
			if got := readFixture(t, policy); got != mbxPolicy {
				t.Errorf("after publish: %q", got)
			}
			if got := strings.Fields(readFixture(t, host.log+".probes")); !slices.Equal(got, []string{"42", "0", "0", "42", "42", "0", "0"}) {
				t.Errorf("lock probes at live write, private stage and publish: %v", got)
			}
			if got := host.files(t); !slices.Equal(got, before) {
				t.Fatalf("after close: %q, want %q", got, before)
			}
		})
	}
}
