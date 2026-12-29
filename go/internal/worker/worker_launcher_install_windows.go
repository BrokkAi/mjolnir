//go:build windows

package worker

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/workerstore"
)

// A checkout's build launcher may still be running when a new worker
// replaces it. Unlink its name with the store's open-image deletion rules.
func removeLauncherLink(path string) error {
	return workerstore.RemoveWindowsWorkerPin("", path)
}

// windowsLauncherPins owns the generation's links into the worker store.
// A setup is unpublished until every pin exists. Cleanup uses the store's
// lock-free remove-pin operation and never waits on the store lock.
type windowsLauncherPins struct {
	worker string
	store  string
	paths  []string
}

func runWindowsLauncherStore(ctx context.Context, worker string, arguments ...string) ([]byte, error) {
	argv := append([]string{"worker", "windows-store"}, arguments...)
	output, err := core.Capture(ctx, exec.Command(worker, argv...))
	if err != nil {
		return nil, err
	}
	if !output.Status.Success() {
		return nil, fmt.Errorf("worker store %s failed: %s", arguments[1], strings.TrimSpace(string(output.Stderr)))
	}
	return output.Stdout, nil
}

func sessionLauncherInstaller(ctx context.Context, workerRoot, store string, setup *gitSetup) (launcherInstaller, error) {
	if store == "" {
		return nil, errors.New("Windows worker launch has no store path")
	}
	if !filepath.IsAbs(store) {
		if !filepath.IsLocal(store) {
			return nil, errors.New("invalid home-relative Windows worker store path")
		}
		home, err := os.UserHomeDir()
		if err != nil {
			return nil, fmt.Errorf("locate Windows worker store: %w", err)
		}
		store = filepath.Join(home, store)
	}
	worker := filepath.Join(workerRoot, "hel.exe")
	output, err := runWindowsLauncherStore(ctx, worker, "--operation", "digest", "--root", worker)
	if err != nil {
		return nil, fmt.Errorf("hash worker for session launchers: %w", err)
	}
	digest := strings.TrimSpace(string(output))
	if _, err := runWindowsLauncherStore(ctx, worker, "--operation", "ensure", "--store", store, "--expected-digest", digest); err != nil {
		return nil, fmt.Errorf("ensure session launcher build is in worker store: %w", err)
	}
	pins := &windowsLauncherPins{worker: worker, store: store}
	setup.cleanup = pins.remove
	return func(bin string, names ...string) error {
		for _, name := range names {
			pin := launcherPath(bin, name)
			if _, err := os.Lstat(pin); err == nil {
				return fmt.Errorf("launcher path already exists: %s", pin)
			} else if !errors.Is(err, os.ErrNotExist) {
				return err
			}
			_, err := runWindowsLauncherStore(ctx, worker, "--operation", "link", "--store", store, "--expected-digest", digest, "--root", pin)
			if err != nil {
				// A lost result may follow a successful link. Only claim our
				// own link, so cleanup never removes a foreign file.
				if original, sourceErr := os.Stat(filepath.Join(store, digest, "hel.exe")); sourceErr == nil {
					if created, pinErr := os.Stat(pin); pinErr == nil && os.SameFile(original, created) {
						pins.paths = append(pins.paths, pin)
					}
				}
				return fmt.Errorf("pin %s: %w", name, err)
			}
			pins.paths = append(pins.paths, pin)
		}
		return nil
	}, nil
}

func (pins *windowsLauncherPins) remove() {
	for _, pin := range pins.paths {
		if _, err := runWindowsLauncherStore(context.Background(), pins.worker, "--operation", "remove-pin", "--store", pins.store, "--root", pin); err != nil {
			slog.Warn("could not remove a Windows session launcher pin", "path", pin, "error", err)
		}
	}
	pins.paths = nil
}
