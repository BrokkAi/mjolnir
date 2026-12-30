//go:build !linux

package buildcache

// localVolume reports no filesystem: only Linux compares where the tool
// caches and mbx's cache are kept.
func localVolume(string) (volume, bool, error) { return volume{}, false, nil }
