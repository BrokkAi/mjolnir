//go:build !darwin

package githubrelevance

func webGPUAvailable() error {
	_, err := probeHardwareAdapters()
	return err
}
