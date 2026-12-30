package buildcache

import (
	"fmt"
	"path/filepath"
	"runtime"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
)

// ToolCacheVolumes is this machine's default native tool cache directory and
// native mbx's cache directory, which are on different filesystems, with the
// space free to an unprivileged user on each.
type ToolCacheVolumes struct {
	ToolsDirectory string
	ToolsFree      uint64
	MbxDirectory   string
	MbxFree        uint64
}

// volume is the filesystem that holds a path.
type volume struct {
	// directory is the existing directory the filesystem was read from.
	directory string
	device    uint64
	free      uint64
	// btrfs is whether the filesystem is Btrfs, whose subvolumes each have
	// their own device number.
	btrfs bool
}

// LocalToolCacheVolumes reports this machine's tool cache directories when a
// session on a local target would keep its native tool caches in the default
// directory and that directory is on a different filesystem from native
// mbx's cache. It is nil when no local target uses the default directory,
// mbx is missing or unusable here, both are on one filesystem, either is a
// network or FUSE filesystem, or this platform's filesystems are not
// compared.
func LocalToolCacheVolumes(config *core.Config, executor core.CommandExecutor) (*ToolCacheVolumes, error) {
	// Only Linux compares the filesystems, so other platforms ask nothing.
	if runtime.GOOS != "linux" {
		return nil, nil
	}
	// Whether a local target's sessions would use the default directory is
	// prepareChecked's decision, asked of it target by target.
	usesDefault := false
	for id, template := range config.Targets {
		if template.SSHConnection() != nil {
			continue
		}
		if settings, ok := toolCacheSettings(config, id, template); ok && configuredToolsDirectory(settings) == nil {
			usesDefault = true
			break
		}
	}
	if !usesDefault {
		return nil, nil
	}
	// Without a usable mbx there is nothing to compare with, so nothing else
	// is read. The directory sessions mount is the one native mbx reports, so
	// it is asked the same way.
	host := CacheHost{}
	facts := directHostFacts(host, executor)
	probed, err := facts.native()
	if err != nil {
		return nil, err
	}
	compatible, ok := classifyNativeMbx(probed).(nativeMbxCompatible)
	if !ok {
		return nil, nil
	}
	mbx, err := facts.cacheDirectory(&compatible.native)
	if err != nil {
		return nil, err
	}
	if !filepath.IsAbs(mbx) {
		return nil, fmt.Errorf("build cache directory %s is not absolute", mbx)
	}
	home, err := host.Home(executor)
	if err != nil {
		return nil, err
	}
	tools, nxHome := nativeToolCachePaths(core.SshHostOsPosix, home, nil)
	toolsVolume, err := localVolume(tools)
	if err != nil {
		return nil, err
	}
	mbxVolume, err := localVolume(mbx)
	if err != nil {
		return nil, err
	}
	same, err := sameFilesystem(toolsVolume, mbxVolume)
	if err != nil || same {
		return nil, err
	}
	// Sessions keep neither mbx's cache nor native tool caches on a network
	// or FUSE filesystem. With either tool cache there, sessions run without
	// both and say so when they start; mbx's is no place to move them to.
	nxDirectory, err := core.NearestExistingDirectory(nxHome)
	if err != nil {
		return nil, err
	}
	filesystems, err := targets.ProbeFilesystemTypes(host.SSH, []string{toolsVolume.directory, nxDirectory, mbxVolume.directory}, executor)
	if err != nil {
		return nil, err
	}
	for _, filesystem := range filesystems {
		if _, unsupported := unsupportedCacheFilesystem(filesystem); unsupported {
			return nil, nil
		}
	}
	return &ToolCacheVolumes{ToolsDirectory: tools, ToolsFree: toolsVolume.free, MbxDirectory: mbx, MbxFree: mbxVolume.free}, nil
}
