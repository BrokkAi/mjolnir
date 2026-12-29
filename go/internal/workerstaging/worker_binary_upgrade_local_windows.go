//go:build windows

package workerstaging

import (
	"errors"
	"log/slog"
	"os"
	"path/filepath"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/workerstore"
	"golang.org/x/sys/windows"
)

// installLocalWindowsWorkerAt is the one local create and upgrade store path.
func installLocalWindowsWorkerAt(executor core.CommandExecutor, store, root, destination, source, digest string, live []string, requireRoot bool) error {
	cancelled := executor.CancellationRequestedWithoutDeadline
	err := workerstore.LinkWindowsWorkerForRootCancelled(store, digest, destination, root, live, requireRoot, cancelled)
	if err == nil {
		return nil
	}
	if !errors.Is(err, os.ErrNotExist) && !errors.Is(err, workerstore.ErrWindowsStoreDigestMismatch) {
		return err
	}
	if cancelled() {
		return core.ErrOperationCancelled
	}
	if err := core.CreateOwnerOnlyDirectory(store); err != nil {
		return err
	}
	uploadDir, err := core.CreateOwnerOnlyTempDir(store, ".upload-")
	if err != nil {
		return err
	}
	defer func() {
		if err := os.RemoveAll(uploadDir); err != nil {
			slog.Warn("could not remove Windows worker upload", "upload", uploadDir, "error", err)
		}
	}()
	upload := filepath.Join(uploadDir, "hel.exe")
	input, err := core.OpenWindowsFile(source, windows.GENERIC_READ, windows.OPEN_EXISTING, windows.FILE_ATTRIBUTE_NORMAL)
	if err != nil {
		return err
	}
	defer input.Close()
	if err := workerstore.CopyWindowsUpload(upload, input, cancelled); err != nil {
		return err
	}
	if cancelled() {
		return core.ErrOperationCancelled
	}
	return workerstore.PublishAndLinkWindowsWorkerForRootCancelled(store, upload, digest, destination, root, live, requireRoot, cancelled)
}

func promoteLocalWindowsWorker(root, staging string) error {
	return workerstore.PromoteWindowsWorker(filepath.Join(root, staging), filepath.Join(root, "hel.exe"))
}

func localWindowsFileDigest(path string, executor core.CommandExecutor) (string, error) {
	return workerstore.WindowsFileDigestCancelled(path, executor.CancellationRequested)
}

func removeLocalWindowsWorkerPin(path string) error {
	return workerstore.RemoveWindowsWorkerPin("", path)
}
