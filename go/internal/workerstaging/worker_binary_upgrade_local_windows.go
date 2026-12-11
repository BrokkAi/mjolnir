//go:build windows

package workerstaging

import (
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"golang.org/x/sys/windows"
)

// installLocalWindowsWorkerAt is the one local create and upgrade store path.
func installLocalWindowsWorkerAt(executor core.CommandExecutor, store, root, destination, source, digest string, live []string, requireRoot bool) error {
	cancelled := executor.CancellationRequestedWithoutDeadline
	err := linkWindowsWorkerForRoot(store, digest, destination, root, live, requireRoot, cancelled)
	if err == nil {
		return nil
	}
	if !errors.Is(err, os.ErrNotExist) && !errors.Is(err, ErrWindowsStoreDigestMismatch) {
		return err
	}
	if cancelled() {
		return core.ErrOperationCancelled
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
			slog.Warn("could not remove Windows worker upload", "upload", uploadDir, "error", err)
		}
	}()
	upload := filepath.Join(uploadDir, "hel.exe")
	input, err := core.OpenWindowsFile(source, windows.GENERIC_READ, windows.OPEN_EXISTING, windows.FILE_ATTRIBUTE_NORMAL)
	if err != nil {
		return err
	}
	defer input.Close()
	if err := copyLocalWindowsUpload(upload, input, cancelled); err != nil {
		return err
	}
	if cancelled() {
		return core.ErrOperationCancelled
	}
	return publishAndLinkWindowsWorkerForRoot(store, upload, digest, destination, root, live, requireRoot, cancelled)
}

// copyLocalWindowsUpload removes any partial bytes if cancellation or I/O fails.
func copyLocalWindowsUpload(path string, input io.Reader, cancelled func() bool) (result error) {
	output, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return err
	}
	defer func() {
		if result != nil {
			result = errors.Join(result, os.Remove(path))
		}
	}()
	_, copyErr := io.Copy(output, cancellableWindowsReader{reader: input, cancelled: cancelled})
	return errors.Join(copyErr, output.Close())
}

func promoteLocalWindowsWorker(root, staging string) error {
	return PromoteWindowsWorker(filepath.Join(root, staging), filepath.Join(root, "hel.exe"))
}
