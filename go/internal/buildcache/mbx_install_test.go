// Port of the tests in mj-build-cache/src/mbx/install.rs, with its test-only
// install_mbx_with.

package buildcache

import (
	"bytes"
	"compress/gzip"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
)

// installMbxWith installs with a home and download chosen by the test.
func installMbxWith(machine core.Machine, executor core.CommandExecutor, homeOverride *string, getBinary func(triple string) (string, error)) (MbxInstallResult, error) {
	prepared, err := prepareMbxWith(machine, executor, homeOverride, getBinary)
	if err != nil {
		return MbxInstallResult{}, err
	}
	defer prepared.drop()
	return prepared.publish(executor)
}

// fakeInstallExecutor answers the installer's commands by purpose.
type fakeInstallExecutor struct {
	mu           sync.Mutex
	commands     []core.CommandSpec
	probeAnswers []core.CommandOutput
	setupError   *string
	sshInstall   bool
	uploaded     []byte
}

// uploadingExecutor is the fake's executor with an upload that keeps what
// it was sent.
type uploadingExecutor struct {
	*funcExecutor
	fake *fakeInstallExecutor
}

func (e *uploadingExecutor) ExecuteWithStdin(command *core.CommandSpec, input io.Reader) (core.CommandOutput, error) {
	data, err := io.ReadAll(input)
	if err != nil {
		return core.CommandOutput{}, err
	}
	e.fake.mu.Lock()
	defer e.fake.mu.Unlock()
	e.fake.commands = append(e.fake.commands, *command)
	e.fake.uploaded = append(e.fake.uploaded, data...)
	return output(0, "", ""), nil
}

func fakeWithProbes(probes ...core.CommandOutput) *fakeInstallExecutor {
	return &fakeInstallExecutor{probeAnswers: probes}
}

func fakeFailingSetup(probes ...core.CommandOutput) *fakeInstallExecutor {
	fake := fakeWithProbes(probes...)
	fake.setupError = stringPointer("mbx setup failed")
	return fake
}

func (f *fakeInstallExecutor) recorded() []core.CommandSpec {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.commands)
}

func (f *fakeInstallExecutor) executor() *funcExecutor {
	return &funcExecutor{execute: func(command *core.CommandSpec) (core.CommandOutput, error) {
		f.mu.Lock()
		defer f.mu.Unlock()
		f.commands = append(f.commands, *command)
		switch {
		case f.sshInstall && command.Purpose == "discover the mbx installation host":
			return core.CommandOutput{Status: 0, Stdout: targets.SSHPodmanProbeFixture([]targets.ProbeFixture{
				{Name: "platform", Status: 0, Stdout: "Linux x86_64\n"},
				{Name: "arch", Status: 0, Stdout: "x86_64\n"},
				{Name: "home", Status: 0, Stdout: "/home/build\n/home/build/.local/share/mbx/bin\n"},
				{Name: "native", Status: 1},
			}), Stderr: []byte{}}, nil
		case f.sshInstall && command.Purpose == "publish and configure the pinned mbx binary":
			version := "/home/build/.local/bin/mbx\nmbx " + MbxVersion + "\n"
			return core.CommandOutput{Status: 0, Stdout: targets.SSHPodmanProbeFixture([]targets.ProbeFixture{
				{Name: "publish", Status: 0},
				{Name: "setup", Status: 0},
				{Name: "profile", Status: 0, Stdout: "changed\n~/.profile\nposix\n/home/build/.local/share/mbx/bin\n"},
				{Name: "native", Status: 0, Stdout: version},
			}), Stderr: []byte{}}, nil
		}
		switch command.Purpose {
		case "detect build cache host platform":
			return output(0, "Linux x86_64\n", ""), nil
		case "detect mbx host architecture":
			return output(0, "x86_64\n", ""), nil
		case "read the container host mbx version":
			if len(f.probeAnswers) == 0 {
				panic("a probe answer was configured")
			}
			answer := f.probeAnswers[0]
			f.probeAnswers = f.probeAnswers[1:]
			return answer, nil
		case "run mbx setup on the container host":
			if f.setupError != nil {
				return output(7, "", *f.setupError), nil
			}
			return output(0, "", ""), nil
		case "resolve the host login profile for the mbx PATH block":
			return output(0, "preview\n~/.bash_profile\nposix\n/home/build/.local/share/mbx/bin", ""), nil
		case "add the mbx PATH block to the container host login profile":
			return output(0, "changed\n~/.bash_profile\nposix\n/home/build/.local/share/mbx/bin", ""), nil
		}
		return output(0, "", ""), nil
	}}
}

func TestSshInstallPreservesPosixPathsInDiscoveryUploadAndPublication(t *testing.T) {
	binary := filepath.Join(t.TempDir(), "mbx")
	payload := slices.Repeat([]byte("x"), 128*1024)
	if err := os.WriteFile(binary, payload, 0o666); err != nil {
		t.Fatal(err)
	}
	fake := &fakeInstallExecutor{sshInstall: true}

	result, err := installMbxWith(sshMachine(), &uploadingExecutor{funcExecutor: fake.executor(), fake: fake}, nil,
		func(string) (string, error) { return binary, nil })
	if err != nil {
		t.Fatal(err)
	}

	if result.Program != "/home/build/.local/bin/mbx" {
		t.Fatalf("program %q", result.Program)
	}
	if result.Kind != MbxInstallKindInstall {
		t.Fatalf("kind %v", result.Kind)
	}
	if result.ProfileFile != "~/.profile" {
		t.Fatalf("profile %q", result.ProfileFile)
	}
	fake.mu.Lock()
	uploaded := slices.Clone(fake.uploaded)
	fake.mu.Unlock()
	if !slices.Equal(uploaded, payload) {
		t.Fatalf("uploaded %d bytes, want %d", len(uploaded), len(payload))
	}
	commands := fake.recorded()
	if len(commands) != 3 {
		t.Fatalf("%d commands", len(commands))
	}
	if !commands[1].SSHGzipStdin {
		t.Fatal("the upload is not compressed")
	}
	upload := commands[1].Args[len(commands[1].Args)-1]
	if !strings.Contains(upload, "/home/build/.local/bin/.mbx.mjolnir-") {
		t.Fatalf("upload %q", upload)
	}
	publish := commands[2].Args[len(commands[2].Args)-1]
	for _, path := range []string{"/home/build/.local/bin/mbx", "/home/build/.mbx.lock", "/home/build/.local/share/mbx/bin"} {
		if !strings.Contains(publish, path) {
			t.Fatalf("publish lacks %s: %q", path, publish)
		}
	}
}

func localMachine() core.Machine { return core.MachineLocal{} }

func sshMachine() core.Machine {
	return core.MachineSsh{
		SSH:              core.SshConnection{Host: "builder.example.test", User: stringPointer("build")},
		WorkspacePrefix:  ".local/share/mjolnir/workspaces",
		TargetBuildCache: &core.TargetBuildCache{},
	}
}

func absentThen(path, version string) []core.CommandOutput {
	return []core.CommandOutput{
		output(1, "", ""),
		output(0, path+"\nmbx "+version+"\n", ""),
	}
}

func cachePreview(nativeMbx *string, offReason core.BuildCacheOff) *core.BuildCachePreview {
	return &core.BuildCachePreview{
		NativeMbx:      nativeMbx,
		MbxProfileFile: stringPointer("~/.profile"),
		Application:    core.BuildCacheApplicationPending{},
		OffReason:      offReason,
	}
}

func installKindText(preview *core.BuildCachePreview) string {
	kind, ok := InstallKind(preview)
	switch {
	case !ok:
		return "none"
	case kind == MbxInstallKindInstall:
		return "install"
	default:
		return "upgrade"
	}
}

func TestInstallOfferTracksAbsentOldCompatibleAndUnsupportedHosts(t *testing.T) {
	for _, check := range []struct {
		preview *core.BuildCachePreview
		want    string
	}{
		{cachePreview(nil, nil), "install"},
		{cachePreview(stringPointer("1.21.0"), nil), "upgrade"},
		{cachePreview(stringPointer("1.22.0"), nil), "upgrade"},
		{cachePreview(stringPointer(MbxVersion), nil), "upgrade"},
	} {
		if got := installKindText(check.preview); got != check.want {
			t.Fatalf("%s: got %s, want %s", optionalText(check.preview.NativeMbx), got, check.want)
		}
	}
	external := cachePreview(stringPointer("1.22.0"), nil)
	external.MbxProfileFile = nil
	if got := installKindText(external); got != "none" {
		t.Fatal(got)
	}
	// A Mac reports its own older mbx, which the Linux release cannot
	// replace, as well as having none.
	for _, native := range []*string{nil, stringPointer("1.16.0")} {
		if got := installKindText(cachePreview(native, core.BuildCacheOffUnsupportedPlatform{Value: "macOS"})); got != "none" {
			t.Fatal(got)
		}
	}
}

func TestDestinationInstallsAbsentMbxAndReplacesOnlyManagedPaths(t *testing.T) {
	home := "/home/build"
	selected, err := destination(home, nil)
	if err != nil {
		t.Fatal(err)
	}
	if selected != (installDestination{supported: true, program: "/home/build/.local/bin/mbx", kind: MbxInstallKindInstall}) {
		t.Fatalf("%#v", selected)
	}
	for _, path := range []string{"/home/build/.local/bin/mbx", "/home/build/.cargo/bin/mbx"} {
		selected, err := destination(home, &NativeMbx{Program: path, Version: "1.21.0"})
		if err != nil {
			t.Fatal(err)
		}
		if selected != (installDestination{supported: true, program: path, kind: MbxInstallKindUpgrade}) {
			t.Fatalf("%#v", selected)
		}
	}
	mise := "/home/build/.local/share/mise/installs/mbx/1.21/bin/mbx"
	unsupported, err := destination(home, &NativeMbx{Program: mise, Version: "1.21.0"})
	if err != nil {
		t.Fatal(err)
	}
	if unsupported != (installDestination{program: mise}) {
		t.Fatalf("%#v", unsupported)
	}
}

func TestLocalInstallCopiesAtomicallyRunsSetupAndVerifiesTheVersion(t *testing.T) {
	skipLocalLinuxCacheHostOnWindows(t)
	temp := t.TempDir()
	home := filepath.Join(temp, "home with ' quotes")
	mkdirAll(t, home)
	binary := filepath.Join(temp, "downloaded-mbx")
	if err := os.WriteFile(binary, []byte("recorded mbx executable"), 0o666); err != nil {
		t.Fatal(err)
	}
	program := filepath.Join(home, ".local/bin/mbx")
	fake := fakeWithProbes(absentThen(program, MbxVersion)...)

	result, err := installMbxWith(localMachine(), fake.executor(), &home, func(triple string) (string, error) {
		if triple != "x86_64" {
			t.Errorf("triple = %s", triple)
		}
		return binary, nil
	})
	if err != nil {
		t.Fatal(err)
	}

	if result.Program != program || result.Version != MbxVersion || result.Kind != MbxInstallKindInstall {
		t.Fatalf("%#v", result)
	}
	if !result.ProfileChanged || result.ProfileFile != "~/.bash_profile" {
		t.Fatalf("%#v", result)
	}
	if readText(t, program) != "recorded mbx executable" {
		t.Fatal("the installed program differs from the download")
	}
	info, err := os.Stat(program)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o755 {
		t.Fatalf("mode = %o", info.Mode().Perm())
	}
	commands := fake.recorded()
	index := slices.IndexFunc(commands, func(command core.CommandSpec) bool {
		return command.Purpose == "run mbx setup on the container host"
	})
	if index < 0 {
		t.Fatal("setup never ran")
	}
	setup := commands[index]
	if setup.Program != program || !slices.Equal(setup.Args, []string{"setup", "--yes"}) {
		t.Fatalf("%#v", setup)
	}
	if !slices.ContainsFunc(commands, func(command core.CommandSpec) bool {
		return command.Purpose == "add the mbx PATH block to the container host login profile"
	}) {
		t.Fatal("the profile was not updated")
	}
}

// shellSSHExecutor runs each SSH command's remote script with a local
// shell, as the remote host would, decompressing gzip-wrapped stdin first.
type shellSSHExecutor struct {
	funcExecutor
	home string
	// xdgDataHome is the login's XDG_DATA_HOME, or "$HOME/data" when empty.
	xdgDataHome string
	mu          sync.Mutex
	commands    []core.CommandSpec
}

func (e *shellSSHExecutor) Execute(command *core.CommandSpec) (core.CommandOutput, error) {
	return e.ExecuteWithStdin(command, bytes.NewReader(nil))
}

func (e *shellSSHExecutor) ExecuteWithoutDeadline(command *core.CommandSpec) (core.CommandOutput, error) {
	return e.Execute(command)
}

func (e *shellSSHExecutor) ExecuteWithStdinWithoutDeadline(command *core.CommandSpec, input io.Reader) (core.CommandOutput, error) {
	return e.ExecuteWithStdin(command, input)
}

func (e *shellSSHExecutor) ExecuteWithStdin(command *core.CommandSpec, input io.Reader) (core.CommandOutput, error) {
	e.mu.Lock()
	e.commands = append(e.commands, command.Clone())
	e.mu.Unlock()
	local := command.Clone()
	local.SSHSession = nil
	// The remote host's login, played by a POSIX shell here. Its PATH and
	// XDG_DATA_HOME are set in the script, where $HOME is already spelled as
	// the shell spells it (on Windows Git's MSYS shell).
	shell, err := core.POSIXShell()
	if err != nil {
		return core.CommandOutput{}, err
	}
	local.Program = shell
	xdgDataHome := `"$HOME/data"`
	if e.xdgDataHome != "" {
		xdgDataHome = shellQuote(e.xdgDataHome)
	}
	login := `export PATH="$HOME/bin:/usr/bin:/bin" XDG_DATA_HOME=` + xdgDataHome + ` SHELL=/bin/sh; `
	// The script reaches the shell in the environment, not on its command
	// line: Git's MSYS shell parses a Windows command line itself and
	// mangles POSIX quoting such as '\'' (the home holds a quote).
	remote := command.Args[len(command.Args)-1]
	local.Args = []string{"-c", `eval "$MJ_REMOTE_SCRIPT"`}
	if local.Env == nil {
		local.Env = map[string]string{}
	}
	local.Env["HOME"] = e.home
	local.Env["MJ_REMOTE_SCRIPT"] = login + remote
	if command.SSHGzipStdin {
		var compressed bytes.Buffer
		writer := gzip.NewWriter(&compressed)
		if _, err := io.Copy(writer, input); err != nil {
			return core.CommandOutput{}, err
		}
		if err := writer.Close(); err != nil {
			return core.CommandOutput{}, err
		}
		local.SSHGzipStdin = false
		local.Env["MJ_REMOTE_SCRIPT"] = login + "gzip -dc | " + remote
		return core.ProcessExecutor{}.ExecuteWithStdin(&local, &compressed)
	}
	return core.ProcessExecutor{}.ExecuteWithStdin(&local, input)
}

func TestSshInstallBatchesDiscoveryCompressedStagingAndPublication(t *testing.T) {
	temp := t.TempDir()
	home := filepath.Join(temp, "remote home with quotes '")
	if err := os.MkdirAll(home, 0o777); err != nil {
		t.Fatal(err)
	}
	{
		tools := filepath.Join(home, "bin")
		if err := os.Mkdir(tools, 0o777); err != nil {
			t.Fatal(err)
		}
		core.InstallFakeCommand(tools, "uname",
			"#!/bin/sh\ncase $1 in -sm) echo 'Linux x86_64';; -m) echo x86_64;; *) exit 1;; esac\n")
		switch runtime.GOOS {
		case "darwin":
			// The simulated Linux host has flock; retain the real fd lock
			// when running its shell script on a Mac without that utility.
			core.InstallFakeCommand(tools, "flock",
				"#!/bin/sh\n[ \"$#\" = 2 ] && [ \"$1\" = -x ] && [ \"$2\" = 9 ] || exit 1\nexec /usr/bin/python3 -c 'import fcntl; fcntl.flock(9, fcntl.LOCK_EX)'\n")
		case "windows":
			// Git's shell, which plays the Linux host here, has no flock and
			// no fd lock to take; this test is about batching, and the
			// lock is proved where flock exists. The call's shape is kept.
			core.InstallFakeCommand(tools, "flock",
				"#!/bin/sh\n[ \"$#\" = 2 ] && [ \"$1\" = -x ] && [ \"$2\" = 9 ] || exit 1\n")
		}
	}
	binary := filepath.Join(temp, "downloaded-mbx")
	content := []byte("#!/bin/sh\ncase $1 in --version) echo 'mbx " + MbxVersion + "';; setup) touch \"$HOME/setup-ran\";; esac\n")
	content = append(content, []byte("#"+strings.Repeat("padding", 20000)+"\n")...)
	if err := os.WriteFile(binary, content, 0o666); err != nil {
		t.Fatal(err)
	}
	if err := setExecutable(binary); err != nil {
		t.Fatal(err)
	}
	executor := &shellSSHExecutor{home: home}
	for _, expectedChanged := range []bool{true, false} {
		executor.mu.Lock()
		executor.commands = nil
		executor.mu.Unlock()
		result, err := installMbxWith(sshMachine(), executor, nil, func(string) (string, error) { return binary, nil })
		if err != nil {
			t.Fatal(err)
		}
		if result.ProfileChanged != expectedChanged {
			t.Fatalf("profile changed %v, want %v", result.ProfileChanged, expectedChanged)
		}
		// The program's path as the stand-in host reports it, read here.
		program, err := core.POSIXShellPathOnHost(result.Program)
		if err != nil {
			t.Fatal(err)
		}
		if installed, err := os.ReadFile(program); err != nil || !bytes.Equal(installed, content) {
			t.Fatalf("installed %s: %v", result.Program, err)
		}
		if _, err := os.Stat(filepath.Join(home, "setup-ran")); err != nil {
			t.Fatal(err)
		}
		executor.mu.Lock()
		commands := slices.Clone(executor.commands)
		executor.mu.Unlock()
		if len(commands) != 3 {
			t.Fatalf("%d commands", len(commands))
		}
		if !commands[1].SSHGzipStdin {
			t.Fatal("the upload is not compressed")
		}
		last := commands[2].Args[len(commands[2].Args)-1]
		if !strings.Contains(last, "mv -f") || !strings.Contains(last, "setup") {
			t.Fatal(last)
		}
	}
}

func TestSetupFailureSurfacesStderrAndStopsBeforeProfileChanges(t *testing.T) {
	skipLocalLinuxCacheHostOnWindows(t)
	temp := t.TempDir()
	home := filepath.Join(temp, "home")
	mkdirAll(t, home)
	binary := filepath.Join(temp, "downloaded-mbx")
	if err := os.WriteFile(binary, []byte("recorded mbx executable"), 0o666); err != nil {
		t.Fatal(err)
	}
	program := filepath.Join(home, ".local/bin/mbx")
	fake := fakeFailingSetup(output(1, "", ""), output(0, program+"\nmbx 1.21.0\n", ""))

	_, err := installMbxWith(localMachine(), fake.executor(), &home, func(string) (string, error) { return binary, nil })
	if err == nil || !strings.Contains(alternate(err), "mbx setup failed") {
		t.Fatalf("error = %v", err)
	}
	if slices.ContainsFunc(fake.recorded(), func(command core.CommandSpec) bool {
		return command.Purpose == "add the mbx PATH block to the container host login profile"
	}) {
		t.Fatal("the profile changed after setup failed")
	}
}

func TestMiseInstallRefusalHappensBeforeDownloadOrHostMutation(t *testing.T) {
	skipLocalLinuxCacheHostOnWindows(t)
	home := "/home/build"
	fake := fakeWithProbes(output(0, "/home/build/.local/share/mise/installs/mbx/1.21/bin/mbx\nmbx 1.21.0\n", ""))
	downloaded := false

	_, err := installMbxWith(localMachine(), fake.executor(), &home, func(string) (string, error) {
		downloaded = true
		return "", errors.New("download should not run")
	})
	if err == nil || !strings.Contains(alternate(err), "mise upgrade") {
		t.Fatalf("error = %v", err)
	}
	if downloaded {
		t.Fatal("the download ran")
	}
	if !all(fake.recorded(), func(command core.CommandSpec) bool {
		return !strings.HasPrefix(command.Purpose, "run mbx setup") && !strings.HasPrefix(command.Purpose, "add the mbx PATH")
	}) {
		t.Fatal("the host was changed")
	}
}

// Hard-won: #1514: disposable staging discarded verified binaries needed for offline repair.
func TestVerifiedDownloadCacheSurvivesStagingCleanupAndSupportsOfflineRetry(t *testing.T) {
	const child = "MJ_MBX_OFFLINE_CACHE_TEST"
	if _, ok := os.LookupEnv(child); !ok {
		root := t.TempDir()
		targets.NewIsolatedTest(targets.TestName(
			"mj_build_cache::mbx::install::tests",
			"TestVerifiedDownloadCacheSurvivesStagingCleanupAndSupportsOfflineRetry",
		)).
			Env(child, "1").
			Env("MJ_INSTANCE", "mbx-offline-cache").
			IsolatedStore(root).
			Run(t)
		return
	}
	destination := pathJoin(pathJoin(pathJoin(core.CurrentDataLayout().MbxDir(), MbxVersion), "x86_64"), "mbx")
	contents := []byte("recorded verified mbx executable")
	if _, err := retainVerifiedDownload(destination, contents); err != nil {
		t.Fatal(err)
	}
	// The real download entry point must reuse its durable cache with no
	// runtime or network.
	if !SetMbxTestReleaseURL("http://127.0.0.1:0/offline") {
		t.Fatal("the test release URL was already set")
	}
	cached, err := PinnedLinuxBinary("x86_64", core.ProcessExecutor{})
	if err != nil {
		t.Fatal(err)
	}
	if cached != destination {
		t.Fatal(cached)
	}
	if readText(t, cached) != string(contents) {
		t.Fatal("the cached binary changed")
	}
}

// Hard-won: #1514: a short profile append left an open function that another append could not repair.
func TestShortProfileAppendRepairsOnlyItsOwnTailOnRetry(t *testing.T) {
	root := t.TempDir()
	home := filepath.Join(root, "home")
	tools := filepath.Join(root, "tools")
	mkdirAll(t, home, tools)
	for _, link := range [][2]string{
		{"sh", "/bin/sh"},
		{"cat", "/bin/cat"},
		{"wc", "/usr/bin/wc"},
		{"awk", "/usr/bin/awk"},
		{"dd", "/bin/dd"},
		{"mkdir", "/bin/mkdir"},
	} {
		if runtime.GOOS == "windows" {
			// The tools are in the namespace of Git's MSYS shell, which plays
			// the host here; a Windows symbolic link cannot name them.
			writeExecutable(t, filepath.Join(tools, link[0]), "#!/bin/sh\nexec "+link[1]+" \"$@\"\n")
			continue
		}
		symlink(t, link[1], filepath.Join(tools, link[0]))
	}
	target := filepath.Join(root, "profile-target")
	profile := filepath.Join(home, ".profile")
	original := []byte("# keep user bytes unchanged\n")
	if err := os.WriteFile(target, original, 0o666); err != nil {
		t.Fatal(err)
	}
	symbolic, err := core.InstallFileLink(target, profile)
	if err != nil {
		t.Fatal(err)
	}
	// The host's paths, as its shell spells them.
	hostHome := installShellPath(t, home)
	hostProfile := hostHome + "/.profile"
	binaryDir := hostHome + "/.local/bin"
	shimDir := hostHome + "/data/mbx/bin"
	block := posixProfileBlock(binaryDir, shimDir)
	fish := fishProfileBlock(binaryDir, shimDir)
	executor := core.ProcessExecutor{}
	lock, err := lockLocalMbx(home, executor)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.release()
	appendCommand := profileHostCommand(t, installShellPath(t, tools), map[string]string{
		"HOME":          hostHome,
		"SHELL":         "/bin/sh",
		"XDG_DATA_HOME": hostHome + "/data",
	}, "update", binaryDir, block, fish, earlierFishProfileBlock(binaryDir, shimDir), "")
	// The update appends its block in one write; a short write leaves the
	// first 70 bytes of it.
	partial := append(slices.Clone(original), ("\n" + block + "\n")[:70]...)
	if runtime.GOOS == "windows" {
		// Windows has no per-process file size limit (RLIMIT_FSIZE; Python
		// has no resource module there) to cut the write short. The profile
		// is left as the Unix run below proves a short write leaves it.
		if err := os.WriteFile(target, partial, 0o666); err != nil {
			t.Fatal(err)
		}
	} else {
		python := lookPath(t, "python3")
		limited := appendCommand
		limited.Args = append([]string{
			"-c",
			"import os,resource,signal,sys; resource.setrlimit(resource.RLIMIT_FSIZE,(int(sys.argv[1]),int(sys.argv[1]))); signal.signal(signal.SIGXFSZ,signal.SIG_IGN); os.execv(sys.argv[2],sys.argv[2:])",
			strconv.Itoa(len(original) + 70),
			limited.Program,
		}, appendCommand.Args...)
		limited.Program = python
		failed := mustRun(t, limited)
		if failed.Status == 0 {
			t.Fatal("the limited append succeeded")
		}
		failure := string(failed.Stderr)
		if !strings.Contains(failure, hostProfile) || !strings.Contains(failure, "I/O error") {
			t.Fatal(failure)
		}
		written, err := os.ReadFile(target)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(written, partial) {
			t.Fatalf("the short write left %q, want %q", written, partial)
		}
	}
	repaired := mustRun(t, appendCommand)
	if repaired.Status != 0 {
		t.Fatal(lossy(repaired.Stderr))
	}
	// The update must write through the link, not put a new file in its place.
	if info, err := os.Lstat(profile); err != nil || symbolic && info.Mode()&os.ModeSymlink == 0 {
		t.Fatal("the profile is no longer a symlink")
	}
	linked, err := os.Stat(profile)
	if err != nil {
		t.Fatal(err)
	}
	if own, err := os.Stat(target); err != nil || !os.SameFile(linked, own) {
		t.Fatal("the profile is no longer a link to its target")
	}
	body := readText(t, target)
	if !strings.HasPrefix(body, string(original)) {
		t.Fatal(body)
	}
	if strings.Count(body, "# >>> mbx (added by Mjolnir) >>>") != 1 || strings.Count(body, "# <<< mbx <<<") != 1 {
		t.Fatal(body)
	}
	if !strings.Contains(body, block) {
		t.Fatal(body)
	}
	shell, err := core.POSIXShell()
	if err != nil {
		t.Fatal(err)
	}
	syntax := mustRun(t, core.NewCommandSpec(shell, []string{"-n", hostProfile}))
	if syntax.Status != 0 {
		t.Fatal(lossy(syntax.Stderr))
	}
	if again := mustRun(t, appendCommand); again.Status != 0 {
		t.Fatal(lossy(again.Stderr))
	}
	if readText(t, target) != body {
		t.Fatal("a repeated update changed the profile")
	}
	external := append(slices.Clone(partial), []byte("\nexport OTHER_CONTENT=preserve\n")...)
	if err := os.WriteFile(target, external, 0o666); err != nil {
		t.Fatal(err)
	}
	refused := mustRun(t, appendCommand)
	if refused.Status == 0 {
		t.Fatal("an incomplete block followed by other content was rewritten")
	}
	refusal := string(refused.Stderr)
	if !strings.Contains(refusal, hostProfile) || !strings.Contains(refusal, "line 3") || !strings.Contains(refusal, "Delete only bytes") {
		t.Fatal(refusal)
	}
	if readText(t, target) != string(external) {
		t.Fatal("the refused update changed the profile")
	}
}

// An Install after the block text changed (a new binary directory, the
// shim directory's spelling, a new fish template) must replace the earlier
// Mjolnir block that ends the profile, repair an interrupted one it can
// recognise, and never write the user's bytes.
func TestProfileUpdateReplacesEarlierMjolnirBlocksAndKeepsUserBytes(t *testing.T) {
	const (
		start = "# >>> mbx (added by Mjolnir) >>>"
		end   = "# <<< mbx <<<"
	)
	// User lines with shell and printf metacharacters.
	before := "export BEFORE='a  b' # 100% \\ $HOME %s\n\n"
	after := "\nalias show='printf \"%s\\n\" \"$1\"' \\\nexport AFTER=\"\\\\\"\n"
	type profileCase struct {
		name    string
		fish    bool
		initial func(current, earlier string) string
		// want is nil when the profile must stay as it was.
		want func(initial, current string) string
		// refused is what a refusal must say; the profile must stay as it was.
		refused string
	}
	cases := []profileCase{
		{name: "earlier POSIX block at the end",
			initial: func(_, earlier string) string { return before + earlier + "\n" },
			want:    func(_, current string) string { return before + current + "\n" }},
		{name: "pre-#2753 fish block at the end", fish: true,
			initial: func(_, earlier string) string { return before + earlier + "\n" },
			want:    func(_, current string) string { return before + current + "\n" }},
		{name: "earlier block and the current block appended after it",
			initial: func(current, earlier string) string { return before + earlier + "\n\n" + current + "\n" },
			want:    func(_, current string) string { return before + current + "\n" }},
		{name: "current block followed by user lines",
			initial: func(current, _ string) string { return before + current + "\n" + after }},
		// Text before the end that Mjolnir owns is the user's.
		{name: "earlier block followed by user lines",
			initial: func(_, earlier string) string { return before + earlier + "\n" + after },
			want:    func(initial, current string) string { return initial + "\n" + current + "\n" }},
		{name: "current block, user lines and an earlier block",
			initial: func(current, earlier string) string { return before + current + "\n" + after + "\n" + earlier + "\n" },
			want:    func(_, current string) string { return before + current + "\n" + after + "\n" + current + "\n" }},
		// The POSIX template is unchanged; only its last lines name directories.
		{name: "interrupted earlier block cut before its directories",
			initial: func(_, earlier string) string { return before + earlier[:strings.Index(earlier, "/opt/earlier")-1] },
			want:    func(_, current string) string { return before + current + "\n" }},
		{name: "interrupted pre-#2753 fish block", fish: true,
			initial: func(_, earlier string) string { return before + earlier[:len(start)+20] },
			want:    func(_, current string) string { return before + current + "\n" }},
		{name: "interrupted earlier block cut after its directories",
			initial: func(_, earlier string) string { return before + earlier[:len(earlier)-5] },
			refused: "incomplete Mj block at line 3 is followed by other content."},
		{name: "NUL byte before an earlier block",
			initial: func(_, earlier string) string { return "export NUL='\x00'\n" + earlier + "\n" },
			refused: "has NUL bytes"},
		{name: "marker text inside a user line without a final newline",
			initial: func(_, _ string) string { return before + "echo '" + start + "' '" + end + "'" },
			want:    func(initial, current string) string { return initial + "\n" + current + "\n" }},
	}
	for _, check := range cases {
		temp := t.TempDir()
		home := filepath.Join(temp, "home")
		tools := filepath.Join(temp, "tools")
		xdgConfig := filepath.Join(temp, "xdg config")
		xdgData := filepath.Join(temp, "xdg data")
		mkdirAll(t, home, tools, filepath.Join(xdgConfig, "fish", "conf.d"))
		// No passwd entry, so the login shell comes from SHELL.
		writeExecutable(t, filepath.Join(tools, "getent"), "#!/bin/sh\nexit 2\n")
		hostHome := installShellPath(t, home)
		binaryDir := hostHome + "/.local/bin"
		shimDir := installShellPath(t, xdgData) + "/mbx/bin"
		current := posixProfileBlock(binaryDir, shimDir)
		// An earlier install had another binary directory, and spelled the
		// shim directory with the slashes XDG_DATA_HOME had (#2757).
		earlier := posixProfileBlock("/opt/earlier/bin", installShellPath(t, xdgData)+"//mbx/bin")
		loginShell := "/bin/sh"
		profile := filepath.Join(home, ".profile")
		if check.fish {
			current = fishProfileBlock(binaryDir, shimDir)
			earlier = earlierFishProfileBlock(binaryDir, shimDir)
			loginShell = "/usr/bin/fish"
			profile = filepath.Join(xdgConfig, "fish", "conf.d", "mbx.fish")
		}
		// The profile is a link to the user's file, which must stay the file
		// the link names.
		target := filepath.Join(temp, "dotfiles", "profile")
		mkdirAll(t, filepath.Dir(target))
		initial := check.initial(current, earlier)
		if err := os.WriteFile(target, []byte(initial), 0o666); err != nil {
			t.Fatal(err)
		}
		if _, err := core.InstallFileLink(target, profile); err != nil {
			t.Fatal(err)
		}
		original, err := os.Stat(target)
		if err != nil {
			t.Fatal(err)
		}
		update := profileHostCommand(t, installShellPath(t, tools)+":/usr/bin:/bin", map[string]string{
			"HOME":            hostHome,
			"SHELL":           loginShell,
			"XDG_CONFIG_HOME": installShellPath(t, xdgConfig),
			"XDG_DATA_HOME":   installShellPath(t, xdgData),
		}, "update", binaryDir, posixProfileBlock(binaryDir, shimDir), fishProfileBlock(binaryDir, shimDir),
			earlierFishProfileBlock(binaryDir, shimDir), "")
		result := mustRun(t, update)
		body := readText(t, target)
		if check.refused != "" {
			if result.Status == 0 || !strings.Contains(string(result.Stderr), check.refused) {
				t.Fatalf("%s: status %d, stderr %q", check.name, result.Status, result.Stderr)
			}
			if body != initial {
				t.Fatalf("%s: the refused update changed the profile to %q", check.name, body)
			}
			continue
		}
		want, status := initial, "unchanged"
		if check.want != nil {
			want, status = check.want(initial, current), "changed"
		}
		if !strings.HasPrefix(string(result.Stdout), status+"\n") {
			t.Fatalf("%s: got %q, want %s (%s)", check.name, result.Stdout, status, result.Stderr)
		}
		if body != want {
			t.Fatalf("%s: got\n%q\nwant\n%q", check.name, body, want)
		}
		if again := mustRun(t, update); !strings.HasPrefix(string(again.Stdout), "unchanged\n") || readText(t, target) != want {
			t.Fatalf("%s: a repeated update changed the profile: %q (%s)", check.name, again.Stdout, again.Stderr)
		}
		// Every write is in place, through the link.
		if own, err := os.Stat(profile); err != nil || !os.SameFile(original, own) {
			t.Fatalf("%s: the profile is no longer the file it was: %v", check.name, err)
		}
	}
}

// Hard-won: #1514: interruption after publishing mbx must be repaired by rerunning Install.
// This fixture installs on the local host; pinned mbx installs require Linux.
func TestInterruptedPublicationRerunConvergesWithoutAdmission(t *testing.T) {
	requireLinux(t)
	fixture := func(executor core.CancellableProcessExecutor, home string) *funcExecutor {
		return &funcExecutor{
			execute: func(command *core.CommandSpec) (core.CommandOutput, error) {
				copied := *command
				copied.Env = maps.Clone(command.Env)
				if copied.Env == nil {
					copied.Env = map[string]string{}
				}
				copied.Env["HOME"] = home
				copied.Env["PATH"] = filepath.Join(home, ".local/bin") + ":/usr/bin:/bin"
				copied.Env["XDG_DATA_HOME"] = filepath.Join(home, "data")
				copied.Env["XDG_CONFIG_HOME"] = filepath.Join(home, "config")
				copied.Args = slices.Clone(command.Args)
				// Read the recorded fixture through Python: concurrent test
				// forks can inherit a staging writer and make script exec
				// return ETXTBSY.
				switch copied.Purpose {
				case "run mbx setup on the container host":
					copied.Args = append([]string{copied.Program}, copied.Args...)
					copied.Program = "/usr/bin/python3"
				case "read the container host mbx version":
					for index, argument := range copied.Args {
						copied.Args[index] = strings.ReplaceAll(argument, `"$resolved" --version`, `/usr/bin/python3 "$resolved" --version`)
					}
				}
				return executor.Execute(&copied)
			},
			cancelled: executor.IsCancelled,
		}
	}
	root := t.TempDir()
	home := filepath.Join(root, "home")
	mkdirAll(t, home)
	marker := filepath.Join(home, "setup-started")
	ready, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ready.Close()
	binary := filepath.Join(root, "recorded-mbx")
	script := fmt.Sprintf(`#!/usr/bin/python3
import os, socket, sys
if '--version' in sys.argv:
    print('mbx %s')
else:
    marker = os.path.join(os.environ['HOME'], 'setup-started')
    if not os.path.exists(marker):
        open(marker, 'w').close()
        sys.stdout.buffer.write(b'x' * 131072)
        sys.stdout.buffer.flush()
        with socket.create_connection(('127.0.0.1', %d)) as ready:
            ready.sendall(b'R')
            ready.recv(1)
`, MbxVersion, ready.Addr().(*net.TCPAddr).Port)
	writeExecutable(t, binary, script)
	var cancelled atomic.Bool
	executor := fixture(core.NewCancellableProcessExecutor(&cancelled), home)
	installDone := make(chan error, 1)
	go func() {
		_, err := installMbxWith(localMachine(), executor, &home, func(string) (string, error) { return binary, nil })
		installDone <- err
	}()
	if err := ready.(*net.TCPListener).SetDeadline(time.Now().Add(30 * time.Second)); err != nil {
		t.Fatal(err)
	}
	signal, err := ready.Accept()
	if err != nil {
		t.Fatal(err)
	}
	defer signal.Close()
	readByte := func() (byte, error) {
		var buffer [1]byte
		if err := signal.SetReadDeadline(time.Now().Add(30 * time.Second)); err != nil {
			return 0, err
		}
		_, err := io.ReadFull(signal, buffer[:])
		return buffer[0], err
	}
	if value, err := readByte(); err != nil || value != 'R' {
		t.Fatalf("signal = %q, %v", value, err)
	}
	program := filepath.Join(home, ".local/bin/mbx")
	if readText(t, program) != readText(t, binary) {
		t.Fatal("the published program differs from the download")
	}
	if info, err := os.Stat(marker); err != nil || !info.Mode().IsRegular() {
		t.Fatal("setup did not start")
	}
	if slices.ContainsFunc(core.UpgradeActiveLabels(), func(label string) bool { return strings.Contains(label, "mbx installation") }) {
		t.Fatal("mbx installation holds daemon admission")
	}
	cancelled.Store(true)
	if err := <-installDone; err == nil {
		t.Fatal("the cancelled install succeeded")
	}
	if _, err := readByte(); !errors.Is(err, io.EOF) {
		t.Fatalf("setup survived its cancelled install: %v", err)
	}

	results := make([]MbxInstallResult, 2)
	failures := make([]error, 2)
	var reruns sync.WaitGroup
	for index := range 2 {
		reruns.Add(1)
		go func() {
			defer reruns.Done()
			executor := fixture(core.NewCancellableProcessExecutor(new(atomic.Bool)), home)
			results[index], failures[index] = installMbxWith(localMachine(), executor, &home, func(string) (string, error) { return binary, nil })
		}()
	}
	reruns.Wait()
	for index := range 2 {
		if failures[index] != nil {
			t.Fatal(failures[index])
		}
		if results[index].Version != MbxVersion {
			t.Fatal(results[index].Version)
		}
	}
	result := results[0]
	profile := pathJoin(home, strings.TrimPrefix(result.ProfileFile, "~/"))
	body := readText(t, profile)
	if strings.Count(body, "# >>> mbx (added by Mjolnir) >>>") != 1 || strings.Count(body, "# <<< mbx <<<") != 1 {
		t.Fatal(body)
	}
	if !strings.Contains(body, posixProfileBlock(filepath.Dir(program), filepath.Join(home, "data/mbx/bin"))) {
		t.Fatal(body)
	}
	entries, err := os.ReadDir(filepath.Dir(program))
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if strings.HasSuffix(entry.Name(), ".tmp") {
			t.Fatalf("a staged upload remains: %s", entry.Name())
		}
	}
}

// Hard-won: #1310: a failed assertion must release the lock before TempDir cleanup.
// Hard-won: 7f871fd03: inherited fixture writers made the shell probe silently select the wrong profile.
func TestProfileBlockSelectsAndUpdatesTheLoginShellFileIdempotently(t *testing.T) {
	type profileCase struct {
		name       string
		loginShell string
		existing   []string
		selected   *string
		shellKind  string
	}
	cases := []profileCase{
		{"zsh", "/bin/zsh", []string{".bash_profile"}, stringPointer("~/.zprofile"), "posix"},
		{"bash-profile", "/bin/bash", []string{".bash_profile", ".bash_login"}, stringPointer("~/.bash_profile"), "posix"},
		{"bash-login", "/usr/bin/bash", []string{".bash_login"}, stringPointer("~/.bash_login"), "posix"},
		{"bash-default", "/bin/bash", nil, stringPointer("~/.profile"), "posix"},
		{"unknown", "/usr/bin/nu", []string{".zprofile", ".bash_profile", ".bash_login"}, stringPointer("~/.profile"), "unknown"},
		{"fish", "/usr/bin/fish", nil, nil, "fish"},
	}

	for _, check := range cases {
		temp := t.TempDir()
		home := filepath.Join(temp, "home "+check.name+" with ' quotes")
		tools := filepath.Join(temp, "tools")
		xdgConfig := filepath.Join(temp, "xdg config")
		xdgData := filepath.Join(temp, "xdg data with ' quote")
		// The host's paths, as its shell spells them.
		hostHome := installShellPath(t, home)
		hostXdgConfig := installShellPath(t, xdgConfig)
		hostXdgData := installShellPath(t, xdgData)
		binaryDir := hostHome + "/.local/bin"
		mkdirAll(t, home, tools)
		core.InstallFakeCommand(tools, "id", "#!/bin/sh\nprintf 'profile-test-user\\n'\n")
		// The login shell is written into the fake rather than handed it in
		// the environment, where Git's MSYS shell would respell a value that
		// looks like a path for the Windows program that runs the fake.
		core.InstallFakeCommand(tools, "getent",
			"#!/bin/sh\nprintf 'profile-test-user:x:1000:1000::/tmp:%s\\n' '"+check.loginShell+"'\n")
		// A concurrent fork can keep fixture writers open past setup. Only
		// the dispatcher is executed; these files are read by sh. They close
		// before the temporary directory is removed, which Windows refuses
		// while a file in it is open.
		for _, name := range []string{"id", "getent"} {
			writer, err := os.OpenFile(filepath.Join(tools, name+".script"), os.O_WRONLY, 0)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				if err := writer.Close(); err != nil {
					t.Error(err)
				}
			})
		}
		for _, name := range check.existing {
			if err := os.WriteFile(filepath.Join(home, name), []byte("export EXISTING_PROFILE=yes"), 0o666); err != nil {
				t.Fatal(err)
			}
		}
		// Preview, lock acquisition and updates share an executor; their total
		// duration depends on the host's shell and process startup speed.
		executor := core.ProcessExecutor{}
		path := installShellPath(t, tools) + ":/usr/bin:/bin"
		environment := map[string]string{
			"HOME":            hostHome,
			"SHELL":           "/bin/sh",
			"XDG_CONFIG_HOME": hostXdgConfig,
			"XDG_DATA_HOME":   hostXdgData,
		}
		command := profileHostCommand(t, path, environment, "preview", binaryDir)
		preview, err := executor.Execute(&command)
		if err != nil {
			t.Fatal(err)
		}
		selection, err := parseProfileSelection(preview.Stdout)
		if err != nil {
			t.Fatalf("%s: %v (%s)", check.name, err, preview.Stderr)
		}
		selected := hostXdgConfig + "/fish/conf.d/mbx.fish"
		profilePath := filepath.Join(xdgConfig, "fish", "conf.d", "mbx.fish")
		if check.selected != nil {
			selected = *check.selected
			profilePath = filepath.Join(home, strings.TrimPrefix(selected, "~/"))
		}
		if selection.file != selected || selection.shellKind != check.shellKind || selection.shimDir != hostXdgData+"/mbx/bin" {
			t.Fatalf("%s: %#v", check.name, selection)
		}

		posixBlock := posixProfileBlock(binaryDir, selection.shimDir)
		fishBlock := fishProfileBlock(binaryDir, selection.shimDir)
		update := profileHostCommand(t, path, environment, "update", binaryDir, posixBlock, fishBlock,
			earlierFishProfileBlock(binaryDir, selection.shimDir),
			"", // The local test caller owns the host lock below.
		)
		profileLock, err := lockLocalMbx(home, executor)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(profileLock.release)
		firstUpdate, err := executor.Execute(&update)
		if err != nil {
			t.Fatal(err)
		}
		if got, want := string(firstUpdate.Stdout), "changed\n"+selected+"\n"+check.shellKind+"\n"+selection.shimDir; got != want {
			t.Fatalf("%s: got %q, want %q (%s)", check.name, got, want, firstUpdate.Stderr)
		}
		secondUpdate, err := executor.Execute(&update)
		if err != nil {
			t.Fatal(err)
		}
		if got, want := string(secondUpdate.Stdout), "unchanged\n"+selected+"\n"+check.shellKind+"\n"+selection.shimDir; got != want {
			t.Fatalf("%s: got %q, want %q", check.name, got, want)
		}
		profile := readText(t, profilePath)
		if slices.ContainsFunc(check.existing, func(name string) bool { return selected == "~/"+name }) &&
			!strings.HasPrefix(profile, "export EXISTING_PROFILE=yes\n# >>> mbx") {
			t.Fatalf("%s: %s", check.name, profile)
		}
		if strings.Count(profile, "# >>> mbx (added by Mjolnir) >>>") != 1 || strings.Count(profile, "# <<< mbx <<<") != 1 {
			t.Fatalf("%s: %s", check.name, profile)
		}
		for _, name := range check.existing {
			if selected != "~/"+name && strings.Contains(readText(t, filepath.Join(home, name)), "# >>> mbx") {
				t.Fatalf("%s: %s was changed", check.name, name)
			}
		}
		if check.shellKind == "unknown" {
			details := profileDetails(&selection, binaryDir)
			if details.Warning == nil || !strings.Contains(*details.Warning, "may not read ~/.profile") {
				t.Fatalf("%s: warning = %s", check.name, optionalText(details.Warning))
			}
			if details.ManualPathLine == nil || !strings.HasPrefix(*details.ManualPathLine, "export PATH='") {
				t.Fatalf("%s: manual line = %s", check.name, optionalText(details.ManualPathLine))
			}
		}
		if check.shellKind == "posix" {
			if !strings.Contains(profile, shellQuote(selection.shimDir)) || !strings.Contains(profile, shellQuote(binaryDir)) ||
				strings.Contains(profile, "$HOME/.local/share/mbx/bin") {
				t.Fatalf("%s: %s", check.name, profile)
			}
		}
	}
}

func TestProfileSelectionFallsBackToShellThenSh(t *testing.T) {
	temp := t.TempDir()
	home := filepath.Join(temp, "home")
	tools := filepath.Join(temp, "tools")
	xdgConfig := filepath.Join(temp, "xdg config")
	xdgData := filepath.Join(temp, "xdg data")
	mkdirAll(t, home, tools)
	writeExecutable(t, filepath.Join(tools, "id"), "#!/bin/sh\nprintf 'test-user\\n'\n")
	writeExecutable(t, filepath.Join(tools, "getent"), "#!/bin/sh\nexit 2\n")
	executor := core.ProcessExecutor{}
	binaryDir := filepath.Join(home, ".local/bin")
	command := profileHostCommand(t, installShellPath(t, tools)+":/usr/bin:/bin", map[string]string{
		"HOME":            installShellPath(t, home),
		"SHELL":           "/usr/bin/zsh",
		"XDG_CONFIG_HOME": installShellPath(t, xdgConfig),
		"XDG_DATA_HOME":   installShellPath(t, xdgData),
	}, "preview", installShellPath(t, binaryDir))
	selectedFile := func() string {
		t.Helper()
		result, err := executor.Execute(&command)
		if err != nil {
			t.Fatal(err)
		}
		selection, err := parseProfileSelection(result.Stdout)
		if err != nil {
			t.Fatal(err)
		}
		return selection.file
	}
	if file := selectedFile(); file != "~/.zprofile" {
		t.Fatal(file)
	}
	command.Env["SHELL"] = ""
	if file := selectedFile(); file != "~/.profile" {
		t.Fatal(file)
	}
}

func TestProfilePreviewAndInstallUseOneSharedRuleScript(t *testing.T) {
	for _, expected := range []string{"getent passwd", "${SHELL:-sh}", `case "$existing" in`, "fish/conf.d/mbx.fish", "XDG_DATA_HOME"} {
		if !strings.Contains(profileScript, expected) {
			t.Fatalf("missing %q", expected)
		}
	}
	directory := "/home/example/.local/bin"
	if !strings.Contains(posixProfileBlock(directory, "/home/example/.local/share/mbx/bin"), "# >>> mbx (added by Mjolnir) >>>") {
		t.Fatal("the POSIX block has no start marker")
	}
	if !strings.Contains(fishProfileBlock(directory, "/home/example/.local/share/mbx/bin"), "# <<< mbx <<<") {
		t.Fatal("the fish block has no end marker")
	}
}

func TestPosixProfileMovesShimAndBinaryDirectoriesAheadOfExistingPathEntries(t *testing.T) {
	temp := t.TempDir()
	home := filepath.Join(temp, "home")
	// Directories on a POSIX host, as the shell that plays it spells them.
	shimDir := installShellPath(t, filepath.Join(temp, "xdg data's/mbx/bin"))
	binaryDir := installShellPath(t, filepath.Join(temp, "local bin's"))
	mkdirAll(t, home)
	block := posixProfileBlock(binaryDir, shimDir)
	if err := os.WriteFile(filepath.Join(home, ".profile"), []byte(block), 0o666); err != nil {
		t.Fatal(err)
	}
	initial := "/usr/bin:" + binaryDir + ":/bin:" + shimDir + ":" + binaryDir
	// PATH is under test, so a shell that keeps the PATH it is given.
	shell, err := core.POSIXShellKeepingPATH()
	if err != nil {
		t.Fatal(err)
	}
	command := core.NewCommandSpec(shell, []string{"-c", `. "$HOME/.profile"; . "$HOME/.profile"; printf '%s' "$PATH"`})
	command.Env = map[string]string{"HOME": home, "PATH": initial}
	result := mustRun(t, command)
	if got, want := string(result.Stdout), shimDir+":"+binaryDir+":/usr/bin:/bin"; got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
}

// The profile blocks compare PATH entries as text, so the profile preview and
// SSH discovery must both spell the shim directory with single slashes.
func TestShimDirectoryCollapsesRepeatedSlashesInXdgDataHome(t *testing.T) {
	temp := t.TempDir()
	home := filepath.Join(temp, "home")
	tools := filepath.Join(home, "bin")
	mkdirAll(t, tools)
	core.InstallFakeCommand(tools, "uname",
		"#!/bin/sh\ncase $1 in -sm) echo 'Linux x86_64';; -m) echo x86_64;; *) exit 1;; esac\n")
	// No passwd entry, so the preview takes the login shell from SHELL.
	core.InstallFakeCommand(tools, "getent", "#!/bin/sh\nexit 2\n")
	hostHome := installShellPath(t, home)
	binaryDir := hostHome + "/.local/bin"
	shell, err := core.POSIXShellKeepingPATH()
	if err != nil {
		t.Fatal(err)
	}
	host, ok := CacheHostForMachine(sshMachine())
	if !ok {
		t.Fatal("no SSH cache host")
	}
	for _, check := range []struct{ xdgDataHome, shimDir string }{
		{"/", "/mbx/bin"},
		{"/x//", "/x/mbx/bin"},
		{"/a//b", "/a/b/mbx/bin"},
		{"///a///b///", "/a/b/mbx/bin"},
		{"/sp ace//*[g]'q/", "/sp ace/*[g]'q/mbx/bin"},
	} {
		// The fish profile path follows the same rule for XDG_CONFIG_HOME.
		preview := profileHostCommand(t, installShellPath(t, tools)+":/usr/bin:/bin", map[string]string{
			"HOME":            hostHome,
			"SHELL":           "/usr/bin/fish",
			"XDG_CONFIG_HOME": check.xdgDataHome,
			"XDG_DATA_HOME":   check.xdgDataHome,
		}, "preview", binaryDir)
		result := mustRun(t, preview)
		selection, err := parseProfileSelection(result.Stdout)
		if err != nil {
			t.Fatalf("%q: %v (%s)", check.xdgDataHome, err, result.Stderr)
		}
		if selection.shimDir != check.shimDir {
			t.Fatalf("%q: preview shim directory %q, want %q", check.xdgDataHome, selection.shimDir, check.shimDir)
		}
		if want := strings.TrimSuffix(check.shimDir, "mbx/bin") + "fish/conf.d/mbx.fish"; selection.shellKind != "fish" || selection.file != want {
			t.Fatalf("%q: preview %s profile %q, want fish profile %q", check.xdgDataHome, selection.shellKind, selection.file, want)
		}

		discovered, err := discoverSSHMbxHost(host, &shellSSHExecutor{home: home, xdgDataHome: check.xdgDataHome}, nil)
		if err != nil {
			t.Fatalf("%q: %v", check.xdgDataHome, err)
		}
		if discovered.shimDir != check.shimDir {
			t.Fatalf("%q: discovered shim directory %q, want %q", check.xdgDataHome, discovered.shimDir, check.shimDir)
		}

		// PATH already holds the directory; the block moves it, adding no
		// second spelling.
		profile := filepath.Join(temp, "profile")
		if err := os.WriteFile(profile, []byte(posixProfileBlock(binaryDir, selection.shimDir)), 0o666); err != nil {
			t.Fatal(err)
		}
		command := core.NewCommandSpec(shell, []string{"-c", `. "$1"; printf '%s' "$PATH"`, "mj-profile", installShellPath(t, profile)})
		command.Env = map[string]string{"PATH": "/usr/bin:" + check.shimDir + ":/bin"}
		path := mustRun(t, command)
		if got, want := string(path.Stdout), check.shimDir+":"+binaryDir+":/usr/bin:/bin"; got != want {
			t.Fatalf("%q: PATH %q, want %q", check.xdgDataHome, got, want)
		}
	}
}

func TestFishProfileIsIdempotentWhenFishIsInstalled(t *testing.T) {
	probeCommand := core.NewCommandSpec("fish", []string{"--version"})
	probe, err := core.ProcessExecutor{}.Execute(&probeCommand)
	if err != nil || probe.Status != 0 {
		return
	}
	temp := t.TempDir()
	home := filepath.Join(temp, "home")
	config := filepath.Join(temp, "xdg config")
	data := filepath.Join(temp, "xdg data")
	binaryDir := filepath.Join(temp, "binary")
	shimDir := filepath.Join(temp, "shim")
	mkdirAll(t, filepath.Join(config, "fish/conf.d"), binaryDir, shimDir)
	file := filepath.Join(config, "fish/conf.d/mbx.fish")
	if err := os.WriteFile(file, []byte(fishProfileBlock(binaryDir, shimDir)), 0o666); err != nil {
		t.Fatal(err)
	}
	path := "/usr/bin:" + binaryDir + ":/bin:" + shimDir + ":" + binaryDir
	fishScript := fmt.Sprintf("source '%s'; source '%s'; string join ':' $PATH", file, file)
	command := core.NewCommandSpec("fish", []string{"-c", fishScript})
	command.Env = map[string]string{"HOME": home, "XDG_CONFIG_HOME": config, "XDG_DATA_HOME": data, "PATH": path}
	result := mustRun(t, command)
	if result.Status != 0 {
		t.Fatal(lossy(result.Stderr))
	}
	if got, want := strings.TrimSpace(string(result.Stdout)), shimDir+":"+binaryDir+":/usr/bin:/bin"; got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
}

func TestInstallerScriptsCoverAbsoluteCandidatesAndMarkedProfilePaths(t *testing.T) {
	for _, expected := range []string{
		"command -v mbx",
		"$HOME/.local/bin/mbx",
		"$HOME/.cargo/bin/mbx",
		"cd -P",
		`case "$resolved" in /*)`,
	} {
		if !strings.Contains(NativeVersionScript, expected) {
			t.Fatalf("missing %q", expected)
		}
	}
}

// profileHostCommand runs profileScript with args as an install runs it on a
// POSIX host, played here by a POSIX shell (on Windows Git's MSYS shell). PATH
// is set in the script. Paths in path, environment and args must be spelled
// as that shell spells them (installShellPath). The script and its arguments
// travel in the environment, since the MSYS shell parses its own command
// line and would mangle their quoting.
func profileHostCommand(t *testing.T, path string, environment map[string]string, args ...string) core.CommandSpec {
	t.Helper()
	shell, err := core.POSIXShell()
	if err != nil {
		t.Fatal(err)
	}
	env := maps.Clone(environment)
	env["MJ_PROFILE_PATH"] = path
	env["MJ_PROFILE_SCRIPT"] = profileScript
	script := `export PATH="$MJ_PROFILE_PATH"; set --`
	for index, arg := range args {
		name := fmt.Sprintf("MJ_PROFILE_ARG_%d", index+1)
		env[name] = arg
		script += ` "$` + name + `"`
	}
	command := core.NewCommandSpec(shell, []string{"-c", script + `; eval "$MJ_PROFILE_SCRIPT"`, "mj-profile"})
	command.Env = env
	return command
}

// installShellPath is path as the POSIX shell that plays an install host
// spells it.
func installShellPath(t *testing.T, path string) string {
	t.Helper()
	spelled, err := core.POSIXShellPath(path)
	if err != nil {
		t.Fatal(err)
	}
	return spelled
}
