//go:build !linux

package buildcache

// Only Linux compares where the tool caches and mbx's cache are kept, and
// LocalToolCacheVolumes returns before either is called elsewhere.

func localVolume(string) (volume, error) { return volume{}, nil }

func sameFilesystem(volume, volume) (bool, error) { return true, nil }
