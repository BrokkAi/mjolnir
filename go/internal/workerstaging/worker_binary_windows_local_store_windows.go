//go:build windows

package workerstaging

// publishAndLinkLocalWindowsWorker is PublishAndLinkWindowsWorker, the one
// Windows store, for a local Windows session's worker.
func publishAndLinkLocalWindowsWorker(store, upload, digest, destination string) error {
	return PublishAndLinkWindowsWorker(store, upload, digest, destination)
}
