// Port of mj-setup/src/setup/machines/tests.rs and the `#[cfg(test)]`
// `machine_probe_fixture` of mj-setup/src/setup/machines.rs.

package setup

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// machineProbeResult is one `(&str, i32, &[u8], &str)` of Rust's
// `machine_probe_fixture`.
type machineProbeResult struct {
	name   string
	code   int
	stdout []byte
	stderr string
}

// machineProbeFixture is what the machine probe's batch prints for the given
// results, named `platform`, `podman`, `docker`, `macos`, `container-version`
// and `container-status`. Tests across this crate stand in for a remote host,
// so they need the real framing rather than a second description of it.
func machineProbeFixture(results ...machineProbeResult) []byte {
	names := []string{"platform", "podman", "docker", "macos", "container-version", "container-status"}
	frames := machineProbeFrames
	var output []byte
	for _, result := range results {
		index := slices.Index(names, result.name)
		if index < 0 {
			panic(fmt.Sprintf("no machine probe is named %q", result.name))
		}
		output = append(output, fmt.Sprintf("%s %d.stderr\n%s\n%s\n", frames.Begin, index, result.stderr, frames.End)...)
		output = append(output, fmt.Sprintf("%s %d.stdout\n", frames.Begin, index)...)
		output = append(output, strings.TrimSuffix(string(result.stdout), "\n")...)
		output = append(output, fmt.Sprintf("\n%s\n%s %d %d\n", frames.End, frames.Status, index, result.code)...)
	}
	return output
}

func sshMachine(host string) core.Machine {
	user := "dev"
	return core.MachineSsh{
		SSH:             core.SshConnection{Host: host, User: &user, ExtraArgs: []string{}},
		WorkspacePrefix: core.DefaultWorkspacePrefix,
	}
}

func foundRuntime(kind RuntimeKind, status CheckStatus) RuntimeProbe {
	return RuntimeProbe{Kind: kind, Status: status}
}

func mustMachineID(t *testing.T, id string) core.MachineID {
	t.Helper()
	machineID, err := core.NewMachineID(id)
	if err != nil {
		t.Fatal(err)
	}
	return machineID
}

// answered is what a probe of `machine` found: a worker platform and Docker,
// no Podman.
func answered(t *testing.T, machineID string, machine core.Machine) MachineProbe {
	return MachineProbe{
		MachineID: mustMachineID(t, machineID),
		Machine:   machine,
		Outcome: MachineProbeOutcomeAnswered{Value: []RuntimeProbe{
			foundRuntime(RuntimeKindBare, CheckStatusReady),
			foundRuntime(RuntimeKindPodman, CheckStatusFixable),
			foundRuntime(RuntimeKindDocker, CheckStatusReady),
		}},
	}
}

// The probe runs outside the configuration lock and the decision inside it,
// so what a probe found reaches the file only for a machine that is still
// the host that was probed, only for the kinds it does not run yet, and
// only once however many clients probe it.
func TestProbedRuntimesAreAddedOnceAndOnlyToTheMachineThatWasProbed(t *testing.T) {
	directory := t.TempDir()
	path := filepath.Join(directory, "config.toml")
	builder := sshMachine("builder.example.test")
	moved := sshMachine("moved.example.test")
	busy := sshMachine("busy.example.test")
	if _, _, err := core.ConfigUpdateTo(path, func(config *core.Config) (struct{}, error) {
		config.Machines[mustMachineID(t, "builder")] = builder
		config.Machines[mustMachineID(t, "moved")] = moved
		config.Machines[mustMachineID(t, "busy")] = busy
		// An existing runtime takes the id the bare runtime would like.
		config.Targets["builder"] = core.TargetTemplateLocalBare{}
		return struct{}{}, nil
	}); err != nil {
		t.Fatal(err)
	}
	probes := []MachineProbe{
		answered(t, "builder", builder),
		answered(t, "moved", moved),
		answered(t, "busy", busy),
	}

	// While they were probed, one machine moved to another host and another
	// gained its Podman runtime from a different client, which it keeps.
	if _, _, err := core.ConfigUpdateTo(path, func(config *core.Config) (struct{}, error) {
		config.Machines[mustMachineID(t, "moved")] = sshMachine("elsewhere.example.test")
		id, podman, ok := machineRuntime("busy", busy, RuntimeKindPodman)
		if !ok {
			t.Fatal("busy runs Podman")
		}
		config.Targets[id] = podman
		return struct{}{}, nil
	}); err != nil {
		t.Fatal(err)
	}

	added, _, err := AddMachineRuntimes(path, probes, func() bool { return false })
	if err != nil {
		t.Fatal(err)
	}
	got := map[core.MachineID][]string{}
	for machine, runtimes := range added {
		ids := []string{}
		for id := range runtimes {
			ids = append(ids, id)
		}
		slices.Sort(ids)
		got[machine] = ids
	}
	want := map[core.MachineID][]string{
		mustMachineID(t, "builder"): {"builder-2", "builder-docker"},
		mustMachineID(t, "busy"):    {"busy", "busy-docker"},
	}
	if len(got) != len(want) {
		t.Fatalf("%v != %v", got, want)
	}
	for machine, ids := range want {
		if !slices.Equal(got[machine], ids) {
			t.Fatalf("%v != %v", got, want)
		}
	}
	text := string(mustReadFile(t, path))
	for _, entry := range [][2]string{{"builder-2", "bare"}, {"builder-docker", "docker"}} {
		id, kind := entry[0], entry[1]
		_, after, found := strings.Cut(text, fmt.Sprintf("[targets.%s]\n", id))
		if !found {
			t.Fatalf("%s is written:\n%s", id, text)
		}
		table, _, _ := strings.Cut(after, "\n[")
		if !strings.Contains(table, fmt.Sprintf("kind = \"%s\"", kind)) {
			t.Fatal(table)
		}
		if !strings.Contains(table, "machine = \"builder\"") {
			t.Fatal(table)
		}
	}
	config := mustLoadConfig(t, path)
	count := 0
	for range config.MachineRuntimes(mustMachineID(t, "moved")) {
		count++
	}
	if count != 0 {
		t.Fatalf("%d", count)
	}
	busyIDs := []string{}
	for id := range config.MachineRuntimes(mustMachineID(t, "busy")) {
		busyIDs = append(busyIDs, id)
	}
	if !slices.Equal(busyIDs, []string{"busy", "busy-docker", "busy-podman"}) {
		t.Fatalf("%v", busyIDs)
	}

	// A second client's probe of the same machine adds nothing and leaves
	// the file as it is.
	again, _, err := AddMachineRuntimes(path, probes, func() bool { return false })
	if err != nil {
		t.Fatal(err)
	}
	if len(again) != 0 {
		t.Fatalf("%v", again)
	}
	if got := string(mustReadFile(t, path)); got != text {
		t.Fatalf("%q != %q", got, text)
	}
}

// shellHost is a remote host played by this machine's own `sh`: the SSH
// command's remote command line runs locally with stub programs first on
// `PATH`, so the real batch script, its quoting and its framing are what is
// tested.
type shellHost struct {
	executorFunc
	stubs    string
	sshCalls atomic.Int64
}

func newShellHost(t *testing.T, stubs ...[2]string) *shellHost {
	t.Helper()
	directory := t.TempDir()
	for _, stub := range stubs {
		path := filepath.Join(directory, stub[0])
		if err := os.WriteFile(path, []byte("#!/bin/sh\n"+stub[1]+"\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(path, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	// The host's shell is a POSIX shell here (on Windows Git's MSYS shell),
	// handed the stubs as it spells them. The remote line travels in the
	// environment: the MSYS shell parses its own command line and would
	// mangle the line's quoting.
	shell, err := core.POSIXShell()
	if err != nil {
		t.Fatal(err)
	}
	shellStubs, err := core.POSIXShellPath(directory)
	if err != nil {
		t.Fatal(err)
	}
	host := &shellHost{stubs: directory}
	host.run = func(command *core.CommandSpec) (core.CommandOutput, error) {
		if command.Program != "ssh" {
			t.Errorf("program %q", command.Program)
		}
		host.sshCalls.Add(1)
		remote := command.Args[len(command.Args)-1]
		local := core.NewCommandSpec(shell, []string{"-c", `export PATH="$MJ_STUBS:/usr/bin:/bin" && eval "$MJ_REMOTE_LINE"`})
		local.Env = map[string]string{"MJ_STUBS": shellStubs, "MJ_REMOTE_LINE": remote}
		return core.ProcessExecutor{}.Execute(&local)
	}
	return host
}

// A machine is probed with one SSH call whose answers every runtime check
// reads, even when one probe's output is far larger than a pipe buffer: the
// probes after it are still framed and judged.
func TestOneSSHCallAnswersEveryRuntimeCheckIncludingAStoppedAppleContainer(t *testing.T) {
	mac := newShellHost(t,
		[2]string{"uname", "echo 'Darwin  aarch64'"},
		[2]string{"podman", `touch "${0%/*}/podman-invoked"; exit 1`},
		// Keep the later Apple results visible after more than a pipe buffer.
		[2]string{"docker", `i=0; while [ $i -lt 2048 ]; do printf '%050d\n' $i >&2; i=$((i+1)); done
echo '{"ServerVersion":"27.3.1","OSType":"linux"}'`},
		[2]string{"sw_vers", "echo 26.1"},
		[2]string{"container", `case "$*" in --version) echo 'container 1.2.3';; 'system status --format json') echo '{"status":"unregistered"}'; exit 1;; *) exit 64;; esac`},
	)
	probe, ok := ProbeMachine(mustMachineID(t, "mac"), sshMachine("mac.example.test"), mac)
	if !ok {
		t.Fatal("an SSH machine is probed")
	}
	if got := mac.sshCalls.Load(); got != 1 {
		t.Fatalf("the machine is asked once: %d", got)
	}
	status := func(kind RuntimeKind) (CheckStatus, string) {
		for found := range probe.Usable() {
			if found.Kind == kind {
				return found.Status, found.Detail
			}
		}
		for found := range probe.Rejected() {
			if found.Kind == kind {
				return found.Status, found.Detail
			}
		}
		t.Fatalf("no %s runtime", kind.Name())
		return "", ""
	}
	if got, _ := status(RuntimeKindBare); got != CheckStatusReady {
		t.Fatalf("%v", got)
	}
	if got, _ := status(RuntimeKindPodman); got != CheckStatusUnsupported {
		t.Fatalf("%v", got)
	}
	if _, err := os.Stat(filepath.Join(mac.stubs, "podman-invoked")); !os.IsNotExist(err) {
		t.Fatalf("podman ran: %v", err)
	}
	dockerStatus, dockerDetail := status(RuntimeKindDocker)
	if dockerStatus != CheckStatusReady || dockerDetail != "Docker 27.3.1 is available." {
		t.Fatalf("%v %q", dockerStatus, dockerDetail)
	}
	appleStatus, appleDetail := status(RuntimeKindAppleContainer)
	if appleStatus != CheckStatusWarning {
		t.Fatalf("%v: %s", appleStatus, appleDetail)
	}
	if !strings.Contains(appleDetail, "starts it automatically") {
		t.Fatal(appleDetail)
	}
	var id string
	var target core.TargetTemplate
	for _, candidate := range probe.Runtimes() {
		if _, apple := candidate.Target.(core.TargetTemplateSshAppleContainer); apple {
			id, target = candidate.ID, candidate.Target
			break
		}
	}
	if target == nil {
		t.Fatal("the runtime resolves to a target on that machine")
	}
	if id != "mac-apple-container" {
		t.Fatalf("%q", id)
	}
	if got := core.RuntimeKindName(target); got != "apple-container" {
		t.Fatalf("%q", got)
	}
}

// A Linux host is told why it cannot run Apple container, and is never
// asked for a `container` command it cannot have.
func TestALinuxMachineIsNeverAskedForAppleContainer(t *testing.T) {
	asked := t.TempDir()
	marker := filepath.Join(asked, "asked")
	// The stubs run in the host's shell, which spells the marker its way.
	shellMarker, err := core.POSIXShellPath(marker)
	if err != nil {
		t.Fatal(err)
	}
	linux := newShellHost(t,
		[2]string{"uname", "echo 'Linux x86_64'"},
		[2]string{"container", fmt.Sprintf("touch '%s'", shellMarker)},
		[2]string{"sw_vers", fmt.Sprintf("touch '%s'", shellMarker)},
	)
	probe, ok := ProbeMachine(mustMachineID(t, "builder"), sshMachine("builder.example.test"), linux)
	if !ok {
		t.Fatal("an SSH machine is probed")
	}
	var rejected *RuntimeProbe
	for found := range probe.Rejected() {
		if found.Kind == RuntimeKindAppleContainer {
			rejected = found
			break
		}
	}
	if rejected == nil {
		t.Fatal("a Linux host is told why it cannot run Apple container")
	}
	if rejected.Status != CheckStatusUnsupported {
		t.Fatalf("%v", rejected.Status)
	}
	if !strings.Contains(rejected.Detail, "macOS only") {
		t.Fatal(rejected.Detail)
	}
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatalf("a Linux host ran a container command: %v", err)
	}
}

func TestAddMachineRuntimesReadOnly(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.toml")
	cfg := core.DefaultConfig()
	machine := sshMachine("builder.example.test")
	cfg.Machines["builder"] = machine
	name, target, _ := machineRuntime("builder", machine, RuntimeKindPodman)
	cfg.Targets[name] = target
	data, err := cfg.MarshalTOML()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err = core.ConfigLoadFrom(path)
	if err != nil {
		t.Fatal(err)
	}
	machine = cfg.Machines["builder"]
	check := func() {
		t.Helper()
		probes := []MachineProbe{{
			MachineID: "builder", Machine: machine, HostOS: core.SshHostOsWindows,
			Outcome: MachineProbeOutcomeAnswered{Value: []RuntimeProbe{{Kind: RuntimeKindBare, Status: CheckStatusReady}}},
		}}
		added, recorded, err := AddMachineRuntimes(path, probes, func() bool { return false })
		if err != nil || len(added) != 0 || len(recorded) != 0 || !strings.Contains(probes[0].found()[0].Detail, name) {
			t.Fatalf("added %v, recorded %v, err %v, probes %+v", added, recorded, err, probes)
		}
		if _, err := os.Stat(path + ".lock"); !os.IsNotExist(err) {
			t.Fatalf("expected no lock file, stat returned %v", err)
		}
	}
	check()
	if runtime.GOOS != "windows" && os.Geteuid() != 0 {
		if err := os.Chmod(dir, 0o500); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			if err := os.Chmod(dir, 0o700); err != nil {
				t.Error(err)
			}
		})
		check()
	}
}

func TestWindowsMachineDiscovery(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.toml")
	var probes []MachineProbe
	var batches, cmd int
	arch := "AMD64\r\n"
	executor := &executorFunc{run: func(c *core.CommandSpec) (core.CommandOutput, error) {
		if c.Args[len(c.Args)-1] == "echo %PROCESSOR_ARCHITECTURE%" {
			cmd++
			return output(arch), nil
		}
		batches++
		return core.CommandOutput{Status: 1, Stderr: []byte("'sh' is not recognized")}, nil
	}}
	_, _, err := core.ConfigUpdateTo(path, func(c *core.Config) (struct{}, error) {
		for _, id := range []core.MachineID{"blocked", "fresh", "existing"} {
			m := sshMachine(string(id) + ".example.test")
			c.Machines[id] = m
			if id != "fresh" {
				kind := RuntimeKindBare
				if id == "blocked" {
					kind = RuntimeKindPodman
				}
				name, target, _ := machineRuntime(string(id), m, kind)
				c.Targets[name] = target
			}
		}
		// dup-win already records dup's host as Windows, so dup's Windows
		// answer is refused on its own probe while the others still save.
		c.Machines["dup"] = sshMachine("dup.example.test")
		twin := sshMachine("dup.example.test").(core.MachineSsh)
		twin.SSH.Os = core.SshHostOsWindows
		c.Machines["dup-win"] = twin
		return struct{}{}, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := core.ConfigLoadFrom(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []core.MachineID{"blocked", "fresh", "existing", "dup"} {
		p, _ := ProbeMachine(id, cfg.Machines[id], executor)
		if got := p.Runtimes(); len(got) != 1 || !got[0].Target.(core.TargetTemplateSshBare).SSH.Os.IsWindows() {
			t.Fatalf("%+v", p)
		}
		probes = append(probes, p)
	}
	added, recorded, err := AddMachineRuntimes(path, probes, func() bool { return false })
	if err != nil || len(added) != 1 || len(added["fresh"]) != 1 || !slices.Equal(recorded, []core.MachineID{"existing", "fresh"}) || !strings.Contains(probes[0].found()[0].Detail, "blocked-podman") || !strings.Contains(probes[3].found()[0].Detail, "machine dup-win already records it") {
		t.Fatalf("%v %v %v %+v", added, recorded, err, probes)
	}
	cfg, err = core.ConfigLoadFrom(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"fresh", "existing"} {
		if !cfg.Targets[id].(core.TargetTemplateSshBare).SSH.Os.IsWindows() {
			t.Fatal(id)
		}
	}
	win := cfg.Machines["fresh"]
	again, _ := ProbeMachine("fresh", win, executor)
	if !cfg.Machines["dup"].(core.MachineSsh).SSH.Os.IsPosix() {
		t.Fatal(cfg.Machines["dup"])
	}
	if batches != 4 || cmd != 5 || len(again.Runtimes()) != 1 {
		t.Fatalf("%d %d %+v", batches, cmd, again)
	}
	arch = "%PROCESSOR_ARCHITECTURE%\r\n"
	failed, _ := ProbeMachine("fresh", win, executor)
	if !strings.Contains(fmt.Sprint(failed.Outcome), "reg delete") {
		t.Fatal(failed)
	}
	literal, _ := ProbeMachine("blocked", cfg.Machines["blocked"], executor)
	if !strings.Contains(literal.Outcome.(MachineProbeOutcomeUnreachable).Detail, "not recognized") {
		t.Fatal(literal)
	}
	for _, test := range []struct {
		uname     string
		status    int
		diagnosis string
	}{
		{"MINGW64_NT-10.0 x86_64", 0, "MINGW64_NT"},
		{"", 0, "operating system None"},
		{"AMD64", 0, "invalid target platform"},
		{"ARM64", 0, "invalid target platform"},
		{"Windows x86_64", 0, "invalid target platform"},
		{"", 255, "status 255"},
		{"", -1, "did not run"},
		{"Darwin arm64", 0, ""},
	} {
		results := []machineProbeResult{{"docker", 0, []byte(`{"ServerVersion":"27.5.1","OSType":"linux"}`), ""}}
		if test.status >= 0 {
			results = append(results, machineProbeResult{"platform", test.status, []byte(test.uname), ""})
		}
		for _, reply := range []string{"AMD64", "%PROCESSOR_ARCHITECTURE%"} {
			calls := 0
			p, _ := ProbeMachine("box", sshMachine("box.test"), &executorFunc{run: func(c *core.CommandSpec) (core.CommandOutput, error) {
				calls++
				if c.Args[len(c.Args)-1] == "echo %PROCESSOR_ARCHITECTURE%" {
					return output(reply), nil
				}
				return core.CommandOutput{Stdout: machineProbeFixture(results...)}, nil
			}})
			if test.diagnosis == "" {
				if calls != 1 || p.HostOS.IsWindows() {
					t.Fatal(test, calls, p)
				}
				continue
			}
			if calls != 2 || p.HostOS.IsWindows() != (reply == "AMD64") {
				t.Fatal(test, reply, calls, p)
			}
			if !p.HostOS.IsWindows() {
				if got := p.Runtimes(); len(got) != 1 || got[0].ID != "box-docker" || !strings.Contains(p.found()[0].Detail, test.diagnosis) {
					t.Fatal(test, p)
				}
			}
		}
	}

}

func TestLinuxMachineUsesOneBatch(t *testing.T) {
	calls := 0
	p, _ := ProbeMachine("linux", sshMachine("linux.test"), &executorFunc{run: func(c *core.CommandSpec) (core.CommandOutput, error) {
		calls++
		return core.CommandOutput{Stdout: machineProbeFixture(machineProbeResult{"platform", 0, []byte("Linux x86_64"), ""})}, nil
	}})
	if calls != 1 || len(p.Runtimes()) != 1 || p.HostOS.IsWindows() {
		t.Fatal(calls, p)
	}
}

// When SSH itself fails, the one call's failure is classified as the
// connectivity check always classified it.
func TestAMachineWhoseSSHFailsIsUnreachableWithTheSSHError(t *testing.T) {
	refused := func(stderr *string) core.CommandExecutor {
		return &executorFunc{run: func(command *core.CommandSpec) (core.CommandOutput, error) {
			if command.Args[len(command.Args)-1] == "echo %PROCESSOR_ARCHITECTURE%" {
				t.Fatal("unexpected Windows probe")
			}
			if stderr != nil {
				return core.CommandOutput{Status: 255, Stdout: []byte{}, Stderr: []byte(*stderr)}, nil
			}
			return core.CommandOutput{}, &core.CommandTimedOut{
				Program: "ssh",
				Purpose: "verify SSH connectivity",
				Timeout: 15 * time.Second,
			}
		}}
	}
	text := func(value string) *string { return &value }
	for _, tc := range []struct {
		stderr                  *string
		expectedDetail          string
		expectedAnsweredNothing bool
	}{
		{text("ssh: connect to host nas port 22: Connection refused\n"), "Connection refused", false},
		{text("Permission denied (publickey)."), "Permission denied", false},
		{text("Host key verification failed."), "Host key verification failed", false},
		{text("Connection timed out"), "Connection timed out", true},
		{text("ssh: connect to host nas port 22: Operation timed out"), "Operation timed out", true},
		// Hard-won: bd97f0dc1: a stalled check on a reachable host read as "did not answer"
		{nil, "did not finish within 15 seconds", false},
	} {
		probe, ok := ProbeMachine(mustMachineID(t, "nas"), sshMachine("nas"), refused(tc.stderr))
		if !ok {
			t.Fatal("an SSH machine is probed")
		}
		unreachable, isUnreachable := probe.Outcome.(MachineProbeOutcomeUnreachable)
		if !isUnreachable {
			t.Fatalf("%#v", probe.Outcome)
		}
		if !strings.Contains(unreachable.Detail, tc.expectedDetail) {
			t.Fatal(unreachable.Detail)
		}
		if unreachable.AnsweredNothing != tc.expectedAnsweredNothing {
			t.Fatalf("%v: %s", unreachable.AnsweredNothing, unreachable.Detail)
		}
	}
}

func TestLegacyWorkspacePrefixRuntimeDiscovery(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.toml")
	body := fmt.Sprintf(`version = %d
[machines.builder]
kind = "ssh"
host = "builder.example.test"
workspace_prefix = "./"
[machines.winbox]
kind = "ssh"
host = "winbox.example.test"
os = "windows"
workspace_prefix = 'C:\'
[targets.winbox]
machine = "winbox"
kind = "bare"
permissions = "guardian"
`, core.ConfigVersion)
	if err := os.WriteFile(path, []byte(body), 0600); err != nil {
		t.Fatal(err)
	}
	config, err := core.ConfigLoadFrom(path)
	if err != nil {
		t.Fatal(err)
	}
	batch := machineProbeFixture(
		machineProbeResult{"platform", 0, []byte("Linux x86_64\n"), ""},
		machineProbeResult{"podman", 127, nil, "podman: command not found"},
		machineProbeResult{"docker", 0, []byte(`{"ServerVersion":"27.5.1","OSType":"linux"}`), ""},
	)
	executor := newFakeExecutor(respond(output(string(batch))), respond(output(string(batch))))
	probe, ok := ProbeMachine("builder", config.Machines["builder"], executor)
	if !ok {
		t.Fatal("builder was not probed")
	}
	configured, _ := probe.WithMachineSettings()
	if raw := probe.Runtimes(); len(raw) != 2 || raw[0].ID != "builder" || raw[1].ID != "builder-docker" {
		t.Fatalf("expected host to support Bare and Docker, got %+v", probe.Outcome)
	}
	runtimes := configured.Runtimes()
	if len(runtimes) != 1 || core.RuntimeKindName(runtimes[0].Target) != RuntimeKindDocker.Name() {
		t.Errorf("expected only Docker to be offered, got %+v", runtimes)
	}
	if !slices.ContainsFunc(configured.found(), func(r RuntimeProbe) bool {
		return r.Kind == RuntimeKindBare && r.Status == CheckStatusFixable && strings.Contains(r.Detail, "workspace_prefix")
	}) {
		t.Errorf("expected fixable bare runtime with prefix diagnosis, got %+v", configured.Outcome)
	}
	checks := machineRuntimeChecks(configStatus{Value: &config}, executor)
	for id, want := range map[string]string{
		"machine.workspace:builder": "/srv/workspaces",
		"machine.workspace:winbox":  `C:\workspaces`,
		"machine:builder":           RuntimeKindDocker.Label(),
	} {
		index := slices.IndexFunc(checks, func(c DoctorCheck) bool { return c.ID == id })
		if index < 0 {
			t.Errorf("missing %s in %+v", id, checks)
			continue
		}
		check := checks[index]
		if check.Status != CheckStatusFixable || !strings.Contains(check.Detail, want) || check.Remediation == nil || *check.Remediation == "" {
			t.Errorf("expected a fix for %s mentioning %s, got %+v", id, want, check)
		}
		if id == "machine:builder" && strings.Contains(check.Detail, RuntimeKindBare.Label()) {
			t.Errorf("doctor recommended bare: %s", check.Detail)
		}
	}

	added, _, err := AddMachineRuntimes(path, []MachineProbe{probe}, func() bool { return false })
	if err != nil {
		t.Fatal(err)
	}
	saved, err := core.ConfigLoadFrom(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(added["builder"]) != 1 || added["builder"]["builder-docker"] == nil ||
		len(saved.Targets) != 2 || saved.Targets["builder-docker"] == nil || saved.Targets["winbox"] == nil {
		t.Errorf("expected only Docker to be added, got %+v, saved %+v", added, saved.Targets)
	}
}
