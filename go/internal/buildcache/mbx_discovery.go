// Port of mj-build-cache/src/mbx/discovery.rs.
//
// What a container host answers about its mbx, asked once.
//
// An SSH host used to answer each read-only question in its own round trip:
// platform, mbx version, cache directory, where the configuration lives, and
// the configuration itself. Here they are framed probes in one script
// (targets.ProbeHelperSh). The script only reads and orders the probes the
// questions depend on. Every decision, including which answers an error is,
// stays in Go and reads the same answers a separate command would have given.
// A local host runs no ssh, so it keeps asking each question itself.

package buildcache

import (
	"fmt"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
)

// discoveryScope is which questions the caller will ask, so a probe nobody
// reads is not run.
type discoveryScope int

const (
	// discoveryScopeInspection: everything an inspection reads, platform and
	// cache directory included.
	discoveryScopeInspection discoveryScope = iota
	// discoveryScopeStaging: the mbx and configuration a launching session
	// stages.
	discoveryScopeStaging
)

// discoveryScript probes the host's answers, framed. `$1` is
// NativeVersionScript, `$2` is configurationReadFramedScript, and `$3` is
// configurationDirectoryScript; they travel as arguments so each stays the one
// text its separate command runs.
func discoveryScript(scope discoveryScope) string {
	platform := ""
	cacheDirectory := ""
	if scope == discoveryScopeInspection {
		platform = `probe platform uname -sm || exit 0
case "$out" in
    Linux*) ;;
    Darwin*) probe native sh -c "$1" hel-mbx; exit 0 ;;
    *) exit 0 ;;
esac
`
		cacheDirectory = "    probe cache_dir \"$program\" cache dir --json\n"
	}
	return targets.ProbeHelperSh + `nl='
'
` + platform + `if probe native sh -c "$1" hel-mbx; then
    program=${out%%"$nl"*}
` + cacheDirectory + `fi
if probe config_dir sh -c "$3" hel-mbx; then
    case "$out" in
        /*) probe config sh -c "$2" hel-mbx "$out/config.toml" ;;
    esac
fi
exit 0
`
}

// hostFacts is a host's answers: batched when it is reached over SSH, asked
// one by one when it is this machine.
type hostFacts struct {
	host     CacheHost
	executor core.CommandExecutor
	// batch is the batched answers; nil when the host answers each question
	// with its own command.
	batch map[string]core.CommandOutput
}

// directHostFacts is a host that answers each question with its own command.
func directHostFacts(host CacheHost, executor core.CommandExecutor) *hostFacts {
	return &hostFacts{host: host, executor: executor}
}

// gatherHostFacts asks an SSH host everything scope reads in one round trip.
func gatherHostFacts(host CacheHost, scope discoveryScope, executor core.CommandExecutor) (*hostFacts, error) {
	facts := directHostFacts(host, executor)
	if host.SSH == nil {
		return facts, nil
	}
	purpose := "discover the container host's build cache"
	if scope == discoveryScopeStaging {
		purpose = "read the container host's mbx and its configuration"
	}
	command := host.ShellCommand(discoveryScript(scope), "hel-mbx-discover", []string{
		NativeVersionScript,
		configurationReadFramedScript,
		configurationDirectoryScript,
	}, purpose)
	output, err := executor.Execute(&command)
	if err != nil {
		return nil, err
	}
	probes := targets.ParseFramedProbes(output.Stdout, targets.DefaultProbeFrames)
	// The script exits 0 whatever its probes did, so another status means the
	// shell or the connection failed before the probes could speak.
	if output.Status != 0 || len(probes) == 0 {
		return nil, fmt.Errorf("%s failed with status %d: %s", purpose, output.Status, trimmedLossy(output.Stderr))
	}
	facts.batch = probes
	return facts, nil
}

// answer is a probe's answer from the batch. A probe the script's own
// ordering skipped is one no caller asks for, so a missing one is a failure.
func (f *hostFacts) answer(name string) (core.CommandOutput, error) {
	output, ok := f.batch[name]
	if !ok {
		return core.CommandOutput{}, fmt.Errorf("the host discovery for %s returned no `%s` answer", f.host.Key(), name)
	}
	return output, nil
}

func (f *hostFacts) platform() (HostPlatform, error) {
	if f.batch == nil {
		return f.host.Platform(f.executor)
	}
	output, err := f.answer("platform")
	if err != nil {
		return 0, fmt.Errorf("%s: %w", platformPurpose, err)
	}
	return parsePlatformOutput(&output)
}

func (f *hostFacts) native() (*NativeMbx, error) {
	if f.batch == nil {
		return ProbeNativeVersion(f.host, f.executor)
	}
	output, err := f.answer("native")
	if err != nil {
		return nil, err
	}
	return nativeFromProbe(&output)
}

func (f *hostFacts) cacheDirectory(native *NativeMbx) (string, error) {
	if f.batch == nil {
		return nativeCacheDirectory(f.host, native, f.executor)
	}
	output, err := f.answer("cache_dir")
	if err != nil {
		return "", err
	}
	return cacheDirectoryFromProbe(output)
}

// config is the host's `config.toml`, or nil when it has none.
func (f *hostFacts) config() (*string, error) {
	if f.batch == nil {
		return hostConfigFile(f.host, f.executor)
	}
	// The directory is read first, so an unusable one is reported before the
	// file it would have held.
	directory, err := f.answer("config_dir")
	if err != nil {
		return nil, err
	}
	if _, err := configurationDirectoryFromProbe(directory); err != nil {
		return nil, err
	}
	file, err := f.answer("config")
	if err != nil {
		return nil, err
	}
	return configurationFileFromFramedProbe(file)
}
