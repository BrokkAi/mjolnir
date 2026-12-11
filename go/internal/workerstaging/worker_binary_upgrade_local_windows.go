//go:build windows

package workerstaging

import (
	"errors"
	"log/slog"
	"os"
	"path/filepath"
)

// stageLocalWindowsWorker publishes outside admission and pins in an existing root.
func stageLocalWindowsWorker(store, root, staging, source, digest string, live []string, requireRoot bool) error {
	destination := filepath.Join(root, staging)
	err := LinkWindowsWorkerForRoot(store, digest, destination, root, live, requireRoot)
	if err == nil {
		return nil
	}
	if !errors.Is(err, os.ErrNotExist) && !errors.Is(err, ErrWindowsStoreDigestMismatch) {
		return err
	}
	if err := os.MkdirAll(store, 0700); err != nil {
		return err
	}
	uploadDir, err := os.MkdirTemp(store, ".upload-")
	if err != nil {
		return err
	}
	defer func() {
		if err := os.RemoveAll(uploadDir); err != nil {
			slog.Warn("could not remove completed Windows worker upload", "upload", uploadDir, "error", err)
		}
	}()
	upload := filepath.Join(uploadDir, "hel.exe")
	if err := installCopyFile(source, upload); err != nil {
		return err
	}
	return PublishAndLinkWindowsWorkerForRoot(store, upload, digest, destination, root, live, requireRoot)
}
func promoteLocalWindowsWorker(root, staging string) error {
	return PromoteWindowsWorker(filepath.Join(root, staging), filepath.Join(root, "hel.exe"))
}
