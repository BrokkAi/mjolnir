//go:build !linux

package githubrelevance

import "errors"

type gpuAdapter struct {
	Name string
	Type int
}

func probeHardwareAdapters() ([]gpuAdapter, error) {
	return nil, errors.New("Vulkan probe is unavailable")
}
