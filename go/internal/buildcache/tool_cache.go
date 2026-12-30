// Port of mj-build-cache/src/tool_cache.rs.
//
// Machine storage shared by native build tools, independently of mbx.

package buildcache

import (
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"path/filepath"
	"runtime"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
)

// ToolCachePrepare places the native build-tool caches for a session on the
// target templateID names, adding their mounts to mounts (Rust
// tool_cache::prepare). Publish all mounts with their placement, or none: a
// cache failure must not leave an unrecorded mount or prevent the requested
// session starting, so it is reported as a notice and the result is nil.
func ToolCachePrepare(config *core.Config, templateID string, mounts *[]core.AdditionalMount, executor core.CommandExecutor) *core.ToolCachePlacement {
	// Publish all mounts with their placement, or none. A cache failure must
	// not leave an unrecorded mount or prevent the requested session starting.
	prepared := append([]core.AdditionalMount{}, (*mounts)...)
	cache, err := prepareChecked(config, templateID, &prepared, executor)
	if err != nil {
		slog.Warn("native build caches unavailable", "error", alternate(err), "template_id", templateID)
		executor.NotifyNotice(l10n.Msg("Native build caches are unavailable: %s. This session will start without them.", alternate(err)))
		return nil
	}
	*mounts = prepared
	return cache
}

func prepareChecked(config *core.Config, templateID string, mounts *[]core.AdditionalMount, executor core.CommandExecutor) (*core.ToolCachePlacement, error) {
	template, ok := config.Targets[templateID]
	if !ok {
		return nil, errors.New("cache target disappeared")
	}
	// Apple's runtime mounts supplemental directories read-only from its own
	// VM, so there is no host directory to share, locally or over SSH; EC2
	// copies the directory instead of mounting it.
	switch template.(type) {
	case core.TargetTemplateAwsEc2, core.TargetTemplateAppleContainer, core.TargetTemplateSshAppleContainer,
		// A sandbox is a VM with no way to mount a host directory.
		core.TargetTemplateSshNitro:
		return nil, nil
	default:
	}
	// Windows hosts cannot bind these directories into a container. A local
	// container's HostOS describes the guest, so check the controller too.
	hostOS := template.HostOS()
	container := template.Container() != nil
	if container && (hostOS.IsWindows() || (template.SSHConnection() == nil && runtime.GOOS == "windows")) {
		return nil, nil
	}
	// Use the same mapping as configuration serialization, including implicit
	// local machines and raw SSH runtimes whose template has no cache fields.
	machines := maps.Clone(config.Machines)
	if machines == nil {
		machines = map[core.MachineID]core.Machine{}
	}
	stored := core.StoredTargetOf(templateID, template, machines)
	var settings *core.TargetBuildCache
	if machine, ok := machines[stored.Machine()]; ok {
		settings = machine.BuildCache()
	}
	if settings != nil && settings.Enabled != nil && !*settings.Enabled {
		return nil, nil
	}
	if hostOS.IsWindows() && settings != nil && settings.ToolsDirectory != nil && !core.IsWindowsAbsolute(*settings.ToolsDirectory) {
		return nil, fmt.Errorf("Windows build cache tools_directory %q must be an absolute path with a drive letter", *settings.ToolsDirectory)
	}
	host, err := CacheHostForPathTarget(template)
	if err != nil {
		return nil, err
	}
	// A container shares these directories through a bind mount, which needs
	// the host's own kernel. Macs and Windows hosts only share bare caches.
	platform, home, homeErr, err := host.PlatformAndHome(executor)
	if err != nil {
		return nil, err
	}
	switch {
	case platform == HostPlatformLinux:
	case !container && (platform == HostPlatformDarwin || platform == HostPlatformWindows):
	default:
		return nil, nil
	}
	if homeErr != nil {
		return nil, homeErr
	}
	var directory string
	if settings != nil && settings.ToolsDirectory != nil {
		directory = core.TextForSSH(hostOS, *settings.ToolsDirectory)
	} else {
		directory = core.JoinForSSH(hostOS, home, ".cache/mjolnir/build")
	}
	nxHome := core.JoinForSSH(hostOS, home, ".nx")
	placement := &core.ToolCachePlacement{Host: host.Key(), Directory: directory, NxHome: nxHome}
	if platform == HostPlatformWindows {
		// The bare worker creates the directories natively. Neither POSIX
		// mkdir nor the shell filesystem probe runs on this host.
		return placement, nil
	}
	if container {
		containerHome := "/home/hel"
		if template := template.Container(); template != nil {
			if value, ok := template.Environment.Get("HOME", core.SshHostOsPosix); ok {
				containerHome = value
			}
		}
		placement.NxHome = core.JoinForSSH(core.SshHostOsPosix, containerHome, ".nx")
	}
	caches := [][2]string{{directory, directory}, {nxHome, placement.NxHome}}
	// Both are checked before the host is touched.
	if container {
		for _, pair := range caches {
			directory, destination := pair[0], pair[1]
			for _, mount := range *mounts {
				if pathStartsWith(mount.Destination, destination) || pathStartsWith(destination, mount.Destination) {
					return nil, fmt.Errorf("an attached directory overlaps native build cache %s", directory)
				}
			}
		}
	}
	sources := make([]string, 0, len(caches))
	for _, pair := range caches {
		sources = append(sources, pair[0])
	}
	create := append([]string{"mkdir", "-p", "-m", "700", "--"}, sources...)
	command := host.Command(create, "create shared native build cache")
	output, err := executor.Execute(&command)
	if err != nil {
		return nil, err
	}
	if output.Status != 0 {
		return nil, fmt.Errorf("create native build cache: %s", lossy(output.Stderr))
	}
	filesystems, err := targets.ProbeFilesystemTypes(host.SSH, sources, executor)
	if err != nil {
		return nil, err
	}
	for index, filesystem := range filesystems[:min(len(filesystems), len(caches))] {
		if reason, ok := core.OverlayUnsupportedFilesystem(filesystem); ok &&
			(reason == "network filesystem" || reason == "FUSE filesystem") {
			return nil, fmt.Errorf("native build cache %s needs a local filesystem; configure build_cache.tools_directory on this machine", caches[index][0])
		}
	}
	if container {
		for _, pair := range caches {
			*mounts = append(*mounts, core.AdditionalMount{
				Source:      pair[0],
				Destination: pair[1],
				Access:      core.MountAccessRw,
			})
		}
	}
	return placement, nil
}

// GoEnvFile is the file `go env -w` writes, as Go itself resolves it from
// environment (cmd/go/internal/cfg.EnvFile over os.UserConfigDir), without
// running go. It is "" when Go has no such file: GOENV=off, or no usable
// configuration directory. A relative result is returned as is; Go resolves
// it against each command's working directory.
func GoEnvFile(environment map[string]string) string {
	if path, _ := core.LookupEnvironment(environment, "GOENV"); path != "" {
		if path == "off" {
			return ""
		}
		return path
	}
	var dir string
	switch runtime.GOOS {
	case "windows":
		dir, _ = core.LookupEnvironment(environment, "APPDATA")
	case "darwin":
		if home := environment["HOME"]; home != "" {
			dir = filepath.Join(home, "Library", "Application Support")
		}
	default:
		if xdg := environment["XDG_CONFIG_HOME"]; xdg != "" {
			// os.UserConfigDir refuses a relative XDG_CONFIG_HOME.
			if !filepath.IsAbs(xdg) {
				return ""
			}
			dir = xdg
		} else if home := environment["HOME"]; home != "" {
			dir = filepath.Join(home, ".config")
		}
	}
	if dir == "" {
		return ""
	}
	return filepath.Join(dir, "go", "env")
}
