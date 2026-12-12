package telemetry

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"sync"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

var eventIDPattern = regexp.MustCompile(`^[0-9a-f]{32}$`)
var spoolDirs = []string{DestinationLocal, DestinationPending, "sent", "rejected"}

type queuedEvent struct {
	event       Event
	destination string
}

// Spool owns event files and the in-memory queue for log events.
type Spool struct {
	root    string
	writeMu sync.Mutex
	queueMu sync.Mutex
	queue   []queuedEvent
	wake    chan struct{}
}

// OpenSpool creates the private spool directories.
func OpenSpool(dataDir string) (*Spool, error) {
	root := filepath.Join(dataDir, "telemetry")
	if err := core.CreateOwnerOnlyDirectory(root); err != nil {
		return nil, err
	}
	for _, dir := range spoolDirs {
		if err := core.CreateOwnerOnlyDirectory(filepath.Join(root, dir)); err != nil {
			return nil, err
		}
	}
	return &Spool{root: root, wake: make(chan struct{}, 1)}, nil
}

// WriteNow publishes an event once across all spool directories.
func (s *Spool) WriteNow(e Event, destination string) (err error) {
	defer func() {
		if err != nil {
			slog.Warn("telemetry spool write failed", "directory", destination, "error", err)
		}
	}()
	if destination != DestinationLocal && destination != DestinationPending {
		return fmt.Errorf("invalid spool destination")
	}
	if !eventIDPattern.MatchString(e.EventID) {
		return fmt.Errorf("invalid event id")
	}
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	name := e.EventID + ".json"
	for _, dir := range spoolDirs {
		_, statErr := os.Lstat(filepath.Join(s.root, dir, name))
		if statErr == nil {
			return nil
		}
		if !errors.Is(statErr, fs.ErrNotExist) {
			return statErr
		}
	}
	data, err := json.Marshal(e)
	if err != nil {
		return err
	}
	dir, err := core.ConfinedDirOpenRoot(filepath.Join(s.root, destination))
	if err != nil {
		return err
	}
	if dir == nil {
		return fmt.Errorf("spool directory missing")
	}
	defer dir.Close() //nolint:errcheck // directory handle
	if publishErr := dir.WriteAtomically(name, data, core.PublishCreateNew); publishErr != nil {
		var exists core.PublishErrorAlreadyExists
		if errors.As(publishErr, &exists) {
			return nil
		}
		return publishErr
	}
	return nil
}

// Queue adds an event without waiting for disk I/O.
func (s *Spool) Queue(e Event, destination string) {
	s.queueMu.Lock()
	s.queue = append(s.queue, queuedEvent{e, destination})
	s.queueMu.Unlock()
	select {
	case s.wake <- struct{}{}:
	default:
	}
}

// Run writes queued events until the context is cancelled.
func (s *Spool) Run(ctx context.Context) error {
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-s.wake:
		}
		for {
			s.queueMu.Lock()
			if len(s.queue) == 0 {
				s.queueMu.Unlock()
				break
			}
			item := s.queue[0]
			s.queue[0] = queuedEvent{}
			s.queue = s.queue[1:]
			s.queueMu.Unlock()
			_ = s.WriteNow(item.event, item.destination)
			if ctx.Err() != nil {
				return nil
			}
		}
	}
}

// Prune removes retained files older than cutoff.
func (s *Spool) Prune(cutoff time.Time) error {
	return s.removeFiles([]string{DestinationLocal, "sent", "rejected"}, &cutoff)
}

// DiscardPending removes unsent events after collection is disabled.
func (s *Spool) DiscardPending() error { return s.removeFiles([]string{DestinationPending}, nil) }

func (s *Spool) removeFiles(dirs []string, cutoff *time.Time) error {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	for _, dir := range dirs {
		path := filepath.Join(s.root, dir)
		entries, err := os.ReadDir(path)
		if err != nil {
			return err
		}
		for _, entry := range entries {
			if entry.IsDir() {
				continue
			}
			info, err := entry.Info()
			if err != nil {
				return err
			}
			if cutoff != nil && !info.ModTime().Before(*cutoff) {
				continue
			}
			if err := os.Remove(filepath.Join(path, entry.Name())); err != nil {
				return err
			}
		}
	}
	return nil
}
