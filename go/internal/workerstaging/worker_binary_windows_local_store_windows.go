//go:build windows

package workerstaging

import "github.com/BrokkAi/mjolnir/go/internal/workerstore"

// publishAndLinkLocalWindowsWorker is PublishAndLinkWindowsWorker, the one
// Windows store, for a local Windows session's worker.
func publishAndLinkLocalWindowsWorker(store, upload, digest, destination string) error {
	return workerstore.PublishAndLinkWindowsWorker(store, upload, digest, destination)
}
