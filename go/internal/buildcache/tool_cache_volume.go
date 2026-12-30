package buildcache

import (
	"fmt"
	"maps"
	"path/filepath"
	"runtime"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// defaultToolsDirectory is where a machine that names no tools_directory
// keeps its native tool caches, under the login home. prepareChecked joins
// the same path.
const defaultToolsDirectory = ".cache/mjolnir/build"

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
	if runtime.GOOS != "linux" || !localTargetUsesDefaultToolsDirectory(config) {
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
	tools := filepath.Join(home, defaultToolsDirectory)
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
	// or FUSE filesystem: with the tools there, sessions run without them
	// and say so when they start, and mbx's is no place to move them to.
	for _, directory := range []string{toolsVolume.directory, mbxVolume.directory} {
		if _, unusable, err := unusableFilesystem(host, directory, executor); err != nil || unusable {
			return nil, err
		}
	}
	return &ToolCacheVolumes{ToolsDirectory: tools, ToolsFree: toolsVolume.free, MbxDirectory: mbx, MbxFree: mbxVolume.free}, nil
}

// localTargetUsesDefaultToolsDirectory is whether sessions on a local target
// would keep native tool caches in the default directory: the target's
// machine does not turn its build cache off or name a tools_directory. The
// settings are read as prepareChecked reads them, one target at a time, so a
// legacy target's own settings apply to that target alone.
func localTargetUsesDefaultToolsDirectory(config *core.Config) bool {
	for id, template := range config.Targets {
		switch template.(type) {
		case core.TargetTemplateLocalBare, core.TargetTemplateLocalPodman, core.TargetTemplateLocalDocker:
		default:
			continue
		}
		machines := maps.Clone(config.Machines)
		if machines == nil {
			machines = map[core.MachineID]core.Machine{}
		}
		var settings *core.TargetBuildCache
		if machine, ok := machines[core.StoredTargetOf(id, template, machines).Machine()]; ok {
			settings = machine.BuildCache()
		}
		if settings == nil || ((settings.Enabled == nil || *settings.Enabled) && settings.ToolsDirectory == nil) {
			return true
		}
	}
	return false
}
