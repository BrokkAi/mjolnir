// Port of mj-build-cache/src/cache_host.rs.
//
// Running commands on the machine that hosts a container target.
//
// A container target's caches live on the host that runs the container
// engine, not on the machine running the controller. This is the one place
// that knows how to reach that host for a local or SSH target, shared by the
// Git clone cache and the mbx build cache.
//
// A host is a machine, not a runtime: local Podman and local Docker are the
// same computer, so they share one identity here and one inspection of it.

package buildcache

import (
	"bytes"
	"errors"
	"fmt"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
)

// homeLifetime is how long a resolved login home is reused. A home does not
// move while a screen is open, and a burst of completions must not probe it
// per keystroke.
const homeLifetime = 600 * time.Second

// resolvedHome is one successfully resolved login home and when it was
// resolved.
type resolvedHome struct {
	recorded time.Time
	home     string
}

// homeCacheKey is the connection a login home belongs to. A destination
// alone is not one: two targets may reach different accounts or machines
// through the same name with another port (`-p`), identity (`-i`) or option
// (`-o`). The arguments are joined with NUL, which no argument can contain,
// so the key stays comparable.
type homeCacheKey struct {
	os          core.SshHostOs
	destination string
	sshArgs     string
}

func homeCacheKeyOf(ssh *core.SshTarget) homeCacheKey {
	return homeCacheKey{os: ssh.Os, destination: ssh.Destination, sshArgs: strings.Join(ssh.SSHArgs, "\x00")}
}

// homes holds successfully resolved login homes.
var homes = struct {
	sync.Mutex
	byHost map[homeCacheKey]resolvedHome
}{byHost: map[homeCacheKey]resolvedHome{}}

// homeLabel is `$0` for the shell that prints a remote home.
const homeLabel = "hel-home"

const homeScript = `printf '%s' "$HOME"`

const homePurpose = "resolve remote home directory"

func parseHomeOutput(output *core.CommandOutput, os core.SshHostOs) (string, error) {
	if output.Status != 0 {
		detail := trimmedLossy(output.Stderr)
		if os.IsWindows() && bytes.Contains(output.Stderr, []byte{0}) {
			if text, ok := core.DecodeUTF16LE(output.Stderr); ok {
				detail = strings.TrimSpace(text)
			}
		}
		return "", fmt.Errorf("Could not resolve remote home: %s", detail)
	}
	var home string
	var err error
	if os.IsWindows() {
		// AutoRun can print arbitrary bytes before cmd's UTF-16 output.
		marker := []byte{'U', 0, 'S', 0, 'E', 0, 'R', 0, 'P', 0, 'R', 0, 'O', 0, 'F', 0, 'I', 0, 'L', 0, 'E', 0, '=', 0}
		start := -1
		for i := 0; i+len(marker) <= len(output.Stdout); i++ {
			match := true
			for j, b := range marker {
				c := output.Stdout[i+j]
				if j%2 == 0 && c >= 'a' && c <= 'z' {
					c -= 'a' - 'A'
				}
				if c != b {
					match = false
					break
				}
			}
			if match && (i == 0 || output.Stdout[i-1] == '\n' || (i >= 2 && output.Stdout[i-2] == '\n' && output.Stdout[i-1] == 0)) {
				start = i + len(marker)
				break
			}
		}
		if start < 0 {
			return "", errors.New("Remote USERPROFILE is missing or empty")
		}
		text, ok := core.DecodeUTF16LE(output.Stdout[start:])
		if !ok {
			return "", errors.New("Remote home is not valid UTF-16LE")
		}
		home, _, _ = strings.Cut(text, "\r\n")
		if home == "" {
			return "", errors.New("Remote USERPROFILE is missing or empty")
		}
	} else {
		home, err = fromUTF8(output.Stdout)
	}
	if err != nil {
		return "", fmt.Errorf("Remote home is not valid UTF-8: %w", err)
	}
	if home == "" {
		return "", errors.New("Remote home is empty")
	}
	absolute := core.IsAbsolute(home)
	if os.IsWindows() {
		absolute = core.IsWindowsAbsolute(home)
	}
	if !absolute {
		return "", errors.New("Remote home is not absolute")
	}
	return home, nil
}

func rememberHome(key homeCacheKey, home string) {
	homes.Lock()
	homes.byHost[key] = resolvedHome{recorded: time.Now(), home: home}
	homes.Unlock()
}

// CacheHost is the machine that hosts a container target's caches (Rust
// enum CacheHost). SSH is nil for the machine running the controller (Rust
// CacheHost::Local), and names the connection otherwise (CacheHost::Ssh).
// Rust's `ssh()` accessor is the field itself.
type CacheHost struct {
	SSH *core.SshTarget
}

// IsLocal reports whether this is the machine running the controller (Rust
// `matches!(host, CacheHost::Local)`).
func (h CacheHost) IsLocal() bool { return h.SSH == nil }

// ResolveTargetInputPath resolves the login home on the machine that owns an
// editable path.
func ResolveTargetInputPath(target core.TargetTemplate, path string, executor core.CommandExecutor) (string, error) {
	return resolveInputPath(target.SSHConnection(), path, executor)
}

// ResolveMachineInputPath resolves the login home on a configured machine, for
// the Settings screen's path fields. An EC2 instance does not exist until a
// session starts, so the only home it can resolve for one is this machine's.
func ResolveMachineInputPath(machine core.Machine, path string, executor core.CommandExecutor) (string, error) {
	var ssh *core.SshConnection
	if machine, ok := machine.(core.MachineSsh); ok {
		ssh = &machine.SSH
	}
	return resolveInputPath(ssh, path, executor)
}

// resolveInputPath expands a leading `~` in path to the login home of the
// host ssh names, or of this machine for nil. It reads `~` by that host's
// separators before preparing the connection, so a path without one never
// depends on the connection's configuration.
func resolveInputPath(ssh *core.SshConnection, path string, executor core.CommandExecutor) (string, error) {
	os := core.ThisMachineOS()
	if ssh != nil {
		os = ssh.Os
	}
	needsHome, err := core.NeedsHomeForSSH(os, path)
	if err != nil {
		return "", err
	}
	if !needsHome {
		return path, nil
	}
	host := CacheHost{}
	if ssh != nil {
		if host, err = cacheHostForSSHInput(*ssh); err != nil {
			return "", err
		}
	}
	home, err := host.Home(executor)
	if err != nil {
		return "", err
	}
	return host.ExpandHome(path, &home)
}

// NeedsHome is core.NeedsHome read by this host's separators: an SSH host's
// own, whatever this controller is.
func (h CacheHost) NeedsHome(path string) (bool, error) {
	if h.SSH == nil {
		return core.NeedsHome(path)
	}
	return core.NeedsHomeForSSH(h.SSH.Os, path)
}

// ExpandHome is core.ExpandHome read and joined by this host's separators.
func (h CacheHost) ExpandHome(path string, home *string) (string, error) {
	if h.SSH == nil {
		return core.ExpandHome(path, home)
	}
	return core.ExpandHomeForSSH(h.SSH.Os, path, home)
}

// HostPlatform is a cache host's operating system, which decides which of
// its sessions can use what the host itself has installed.
type HostPlatform int

const (
	// HostPlatformLinux: containers run on the host's own kernel, so they can
	// mount its caches and run its mbx.
	HostPlatformLinux HostPlatform = iota
	// HostPlatformDarwin: bare sessions run on the Mac itself and use its
	// native tools. Its containers run Linux in a virtual machine, which can
	// neither run a macOS executable nor rely on the Mac's filesystems for
	// shared locks.
	HostPlatformDarwin
	// HostPlatformWindows: a Windows controller. It has no `uname` to ask,
	// runs no bare workers, and its container engine runs in a VM this
	// machine's paths do not reach.
	HostPlatformWindows
)

// platformPurpose is what the platform probe is called in a failure.
const platformPurpose = "detect build cache host platform"

// parsePlatformOutput reads the answer to `uname -sm`, however the probe was
// run: on its own or framed in a batch with other probes.
func parsePlatformOutput(output *core.CommandOutput) (HostPlatform, error) {
	if output.Status != 0 {
		return 0, fmt.Errorf("%s failed with status %d: %s", platformPurpose, output.Status, trimmedLossy(output.Stderr))
	}
	text, err := fromUTF8(output.Stdout)
	if err != nil {
		return 0, fmt.Errorf("decode build cache host platform: %w", err)
	}
	platform, err := targets.TargetPlatformParse(text)
	if err != nil {
		return 0, err
	}
	switch platform.Os {
	case targets.TargetOsDarwin:
		return HostPlatformDarwin, nil
	case targets.TargetOsLinux:
		return HostPlatformLinux, nil
	case targets.TargetOsWindows:
		return HostPlatformWindows, nil
	}
	panic(fmt.Sprintf("unclassified target os %v", platform.Os))
}

// Platform asks the host itself, not the controller or a container on that
// host.
func (h CacheHost) Platform(executor core.CommandExecutor) (HostPlatform, error) {
	if h.SSH == nil && runtime.GOOS == "windows" {
		return HostPlatformWindows, nil
	}
	command := h.Command([]string{"uname", "-sm"}, platformPurpose)
	output, err := executor.Execute(&command)
	if err != nil {
		return 0, err
	}
	return parsePlatformOutput(&output)
}

// CacheHostForTarget is the host whose caches a runtime target's containers
// mount (Rust CacheHost::for_target), or false for a target that has none.
func CacheHostForTarget(target *core.TargetsTargetTemplate) (CacheHost, bool) {
	switch target.Kind {
	case core.TargetsTargetTemplateLocalPodman, core.TargetsTargetTemplateLocalDocker,
		core.TargetsTargetTemplateAppleContainer:
		return CacheHost{}, true
	case core.TargetsTargetTemplateSshPodman, core.TargetsTargetTemplateSshDocker,
		core.TargetsTargetTemplateSshAppleContainer:
		ssh := target.SSH.Clone()
		return CacheHost{SSH: &ssh}, true
	// The host's caches are directories a container mounts; a sandbox is a
	// VM and cannot, so it has no cache host. Bare targets have none either.
	case core.TargetsTargetTemplateSshNitro, core.TargetsTargetTemplateLocalBare,
		core.TargetsTargetTemplateSshBare:
		return CacheHost{}, false
	}
	panic(fmt.Sprintf("unclassified target template kind %v", target.Kind))
}

// CacheHostForMachine is the host a configured machine is, or false for a
// machine that has no standing host: an EC2 launch template creates an
// instance per session, so nothing persists between them to cache.
func CacheHostForMachine(machine core.Machine) (CacheHost, bool) {
	switch machine := machine.(type) {
	case core.MachineLocal:
		return CacheHost{}, true
	case core.MachineSsh:
		ssh := core.SshTargetFromSshConnection(&machine.SSH)
		return CacheHost{SSH: &ssh}, true
	case core.MachineAwsEc2:
		return CacheHost{}, false
	}
	panic(fmt.Sprintf("unclassified machine %T", machine))
}

// CacheHostForPathTarget is the host that owns a path a target's runtime
// reads. Unlike CacheHostForTarget, every target kind has one: a bare
// target's paths live on its machine, and an EC2 template's editable paths
// are this machine's, because no instance exists before a session starts.
func CacheHostForPathTarget(target core.TargetTemplate) (CacheHost, error) {
	switch target := target.(type) {
	case core.TargetTemplateSshBare:
		return cacheHostForSSHInput(target.SSH)
	case core.TargetTemplateSshPodman:
		return cacheHostForSSHInput(target.SSH)
	case core.TargetTemplateSshDocker:
		return cacheHostForSSHInput(target.SSH)
	case core.TargetTemplateSshAppleContainer:
		return cacheHostForSSHInput(target.SSH)
	case core.TargetTemplateSshNitro:
		return cacheHostForSSHInput(target.SSH)
	case core.TargetTemplateLocalBare, core.TargetTemplateLocalPodman, core.TargetTemplateLocalDocker,
		core.TargetTemplateAppleContainer, core.TargetTemplateAwsEc2:
		return CacheHost{}, nil
	}
	panic(fmt.Sprintf("unclassified target template %T", target))
}

// CacheHostForPathMachine is the host that owns a path on a configured
// machine. An EC2 machine has no standing instance, so its editable paths
// are this machine's.
func CacheHostForPathMachine(machine core.Machine) (CacheHost, error) {
	if machine, ok := machine.(core.MachineSsh); ok {
		return cacheHostForSSHInput(machine.SSH)
	}
	return CacheHost{}, nil
}

// cacheHostForSSHInput is an SSH host reached with the identity file as this
// machine reads it: `~` in a configured key path is the controller user's
// home.
func cacheHostForSSHInput(ssh core.SshConnection) (CacheHost, error) {
	if ssh.IdentityFile != nil {
		expanded, err := core.ExpandLocal(*ssh.IdentityFile)
		if err != nil {
			return CacheHost{}, err
		}
		ssh.IdentityFile = &expanded
	}
	target := core.SshTargetFromSshConnection(&ssh)
	return CacheHost{SSH: &target}, nil
}

// Home is the login home on this host, cached for ten minutes per host. Only
// a successful answer is cached; a host that was unreachable is retried.
func (h CacheHost) Home(executor core.CommandExecutor) (string, error) {
	if h.SSH == nil {
		home, ok := core.UserHome()
		if !ok {
			return "", errors.New("Cannot expand ~: the home directory is unavailable.")
		}
		return home, nil
	}
	key := homeCacheKeyOf(h.SSH)
	homes.Lock()
	resolved, ok := homes.byHost[key]
	homes.Unlock()
	if ok && time.Since(resolved.recorded) < homeLifetime {
		return resolved.home, nil
	}
	var command core.CommandSpec
	if h.SSH.Os.IsWindows() {
		command = core.SSHWindowsEnvironmentProbe(core.SshTrafficClassControl, h.SSH, true).
			WithPurpose(homePurpose)
	} else {
		command = h.ShellCommand(homeScript, homeLabel, nil, homePurpose)
	}
	output, err := executor.Execute(&command)
	if err != nil {
		return "", err
	}
	home, err := parseHomeOutput(&output, h.SSH.Os)
	if err != nil {
		return "", err
	}
	rememberHome(key, home)
	return home, nil
}

// PlatformAndHome is the platform and the login home, which an SSH host
// answers in one round trip. The home is reported separately (homeErr) so a
// caller that has no use for it on this platform is not failed by it; a local
// host runs no command for either.
func (h CacheHost) PlatformAndHome(executor core.CommandExecutor) (platform HostPlatform, home string, homeErr error, err error) {
	if h.SSH == nil {
		platform, err = h.Platform(executor)
		if err != nil {
			return 0, "", nil, err
		}
		home, homeErr = h.Home(executor)
		return platform, home, homeErr, nil
	}
	if h.SSH.Os.IsWindows() {
		// The framed probe is a POSIX script; a Windows host is configured
		// as one, so only its home needs asking.
		home, homeErr = h.Home(executor)
		return HostPlatformWindows, home, homeErr, nil
	}
	script := targets.ProbeHelperSh + "probe platform uname -sm || exit 0\nprobe home sh -c \"$1\" " + homeLabel + "\nexit 0\n"
	command := h.ShellCommand(script, "hel-platform-home", []string{homeScript},
		"detect build cache host platform and home")
	output, err := executor.Execute(&command)
	if err != nil {
		return 0, "", nil, err
	}
	probes := targets.ParseFramedProbes(output.Stdout, targets.DefaultProbeFrames)
	platformOutput, ok := probes["platform"]
	if !ok {
		return 0, "", nil, fmt.Errorf("%s failed with status %d: %s", command.Purpose, output.Status, trimmedLossy(output.Stderr))
	}
	platform, err = parsePlatformOutput(&platformOutput)
	if err != nil {
		return 0, "", nil, err
	}
	if homeOutput, ok := probes["home"]; !ok {
		homeErr = errors.New("the host did not report its home")
	} else if home, homeErr = parseHomeOutput(&homeOutput, h.SSH.Os); homeErr == nil {
		rememberHome(homeCacheKeyOf(h.SSH), home)
	}
	return platform, home, homeErr, nil
}

// Key is an identity for this host, used to key cached host-side answers.
// Every runtime on one machine shares it.
func (h CacheHost) Key() string {
	if h.SSH == nil {
		return "local"
	}
	return "ssh:" + h.SSH.Destination
}

// Command runs remote, an argv, on the host.
func (h CacheHost) Command(remote []string, purpose string) core.CommandSpec {
	var command core.CommandSpec
	if h.SSH == nil {
		command = core.NewCommandSpec(remote[0], append([]string{}, remote[1:]...))
	} else {
		command = core.SSHCommandOwned(core.SshTrafficClassControl, h.SSH, remote)
	}
	return command.WithPurpose(purpose)
}

// ShellCommand runs script through `sh -c` on the host. label becomes `$0`,
// and arguments become `$1` onwards.
func (h CacheHost) ShellCommand(script, label string, arguments []string, purpose string) core.CommandSpec {
	remote := append([]string{"sh", "-c", script, label}, arguments...)
	return h.Command(remote, purpose)
}

// commandWithAgentForwarding is Command on an SSH container host with the
// controller's agent forwarded. The agent is needed only by host-side Git
// operations; the socket itself stays on the controller and OpenSSH exposes a
// temporary forwarding socket to the remote command.
func (h CacheHost) commandWithAgentForwarding(remote []string, purpose string) core.CommandSpec {
	if h.SSH == nil {
		return h.Command(remote, purpose)
	}
	if _, ok := core.ResolvedSocket(); !ok || sshAgentForwardingIsConfigured(h.SSH) {
		return h.Command(remote, purpose)
	}
	forwarded := *h.SSH
	forwarded.SSHArgs = append(append([]string{}, h.SSH.SSHArgs...), "-o", "ForwardAgent=yes")
	// The forwarded copy is a different connection to ssh, but the same
	// account and disk: a full disk it finds is the original's.
	return CacheHost{SSH: &forwarded}.Command(remote, purpose).WithStorageOwner(h.SSH)
}

func sshAgentForwardingIsConfigured(ssh *core.SshTarget) bool {
	for _, argument := range ssh.SSHArgs {
		if argument == "-A" || argument == "-a" {
			return true
		}
		option := strings.TrimPrefix(argument, "-o")
		if name, _, ok := strings.Cut(option, "="); ok && strings.EqualFold(name, "ForwardAgent") {
			return true
		}
	}
	return false
}
