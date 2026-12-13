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
	"reflect"
	"regexp"
	"sync"
	"sync/atomic"
	"syscall"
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
	root     string
	consent  string
	writeMu  sync.Mutex
	failures map[string]map[spoolFailure]bool
	queueMu  sync.Mutex
	queue    []queuedEvent
	wake     chan struct{}
}

// OpenSpool creates the private spool directories.
func OpenSpool(dataDir, consent string) (*Spool, error) {
	root := filepath.Join(dataDir, "telemetry")
	if err := core.CreateOwnerOnlyDirectory(root); err != nil {
		return nil, err
	}
	for _, dir := range spoolDirs {
		if err := core.CreateOwnerOnlyDirectory(filepath.Join(root, dir)); err != nil {
			return nil, err
		}
	}
	return &Spool{root: root, consent: consent, wake: make(chan struct{}, 1)}, nil
}

type spoolFailure struct {
	errno    syscall.Errno
	kind     reflect.Type
	sentinel string
}

func classifySpoolFailure(err error) spoolFailure {
	var errno syscall.Errno
	if errors.As(err, &errno) {
		return spoolFailure{errno: errno}
	}
	for _, pair := range []struct {
		err  error
		name string
	}{{fs.ErrPermission, "permission"}, {fs.ErrNotExist, "not_exist"}, {fs.ErrExist, "exist"}, {fs.ErrClosed, "closed"}} {
		if errors.Is(err, pair.err) {
			return spoolFailure{sentinel: pair.name}
		}
	}
	for errors.Unwrap(err) != nil {
		err = errors.Unwrap(err)
	}
	return spoolFailure{kind: reflect.TypeOf(err)}
}

// WriteNow publishes an event once across all spool directories.
func (s *Spool) WriteNow(e Event, destination string) (err error) {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	published := false
	defer func() {
		if err == nil {
			if published {
				delete(s.failures, destination)
			}
			return
		}
		cause := classifySpoolFailure(err)
		if s.failures == nil {
			s.failures = make(map[string]map[spoolFailure]bool)
		}
		if s.failures[destination] == nil {
			s.failures[destination] = make(map[spoolFailure]bool)
		}
		if !s.failures[destination][cause] {
			s.failures[destination][cause] = true
			slog.Warn("telemetry spool write failed", "directory", destination, "error", err)
		}
	}()
	if destination != DestinationLocal && destination != DestinationPending {
		return fmt.Errorf("invalid spool destination")
	}
	if !eventIDPattern.MatchString(e.EventID) {
		return fmt.Errorf("invalid event id")
	}
	name := e.EventID + ".json"
	dirs := []string{DestinationLocal, "sent", "rejected", DestinationPending}
	entries, err := os.ReadDir(filepath.Join(s.root, DestinationPending))
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	for _, entry := range entries {
		if entry.IsDir() && ValidConsent(entry.Name()) {
			dirs = append(dirs, filepath.Join(DestinationPending, entry.Name()))
		}
	}
	for _, dir := range dirs {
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
	path := filepath.Join(s.root, destination)
	if destination == DestinationPending {
		if !ValidConsent(s.consent) {
			return fmt.Errorf("invalid pending consent generation")
		}
		path = filepath.Join(path, s.consent)
		if err := core.CreateOwnerOnlyDirectory(path); err != nil {
			return err
		}
	}
	dir, err := core.ConfinedDirOpenRoot(path)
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
	published = true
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

// DiscardPending removes pending events of every generation but the
// spool's own (all of them when it has none). It goes through confined
// directory handles, so a link in the spool is removed itself and never
// followed.
func (s *Spool) DiscardPending() error {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	pending, err := s.openSubdirectory(DestinationPending)
	if err != nil || pending == nil {
		return err
	}
	defer pending.Close() //nolint:errcheck // directory handle
	entries, err := pending.Entries()
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if entry.Kind != core.EntryKindDirectory {
			if err := pending.RemoveFile(entry.Name); err != nil {
				return err
			}
			continue
		}
		if s.consent != "" && entry.Name == s.consent {
			continue
		}
		generation, err := pending.OpenDir(entry.Name)
		if err != nil {
			return err
		}
		if generation != nil {
			files, err := generation.Entries()
			if err == nil {
				for _, file := range files {
					if file.Kind == core.EntryKindFile {
						if err = generation.RemoveFile(file.Name); err != nil {
							break
						}
					}
				}
			}
			generation.Close() //nolint:errcheck // directory handle
			if err != nil {
				return err
			}
		}
		if err := pending.RemoveDir(entry.Name); err != nil {
			return err
		}
	}
	return nil
}

// openSubdirectory opens one spool directory without following links; nil
// when the spool or the directory does not exist.
func (s *Spool) openSubdirectory(name string) (*core.ConfinedDir, error) {
	root, err := core.ConfinedDirOpenRoot(s.root)
	if err != nil || root == nil {
		return nil, err
	}
	defer root.Close() //nolint:errcheck // directory handle
	return root.OpenDir(name)
}

func (s *Spool) removeFiles(dirs []string, cutoff *time.Time) error {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	for _, name := range dirs {
		dir, err := s.openSubdirectory(name)
		if err != nil {
			return err
		}
		if dir == nil {
			continue
		}
		err = func() error {
			defer dir.Close() //nolint:errcheck // directory handle
			entries, err := dir.Entries()
			if err != nil {
				return err
			}
			for _, entry := range entries {
				if entry.Kind != core.EntryKindFile {
					continue
				}
				// The directory was opened without following links, so this
				// path names a file in it; Lstat does not follow a link there.
				info, err := os.Lstat(filepath.Join(dir.Path(), entry.Name))
				if err != nil {
					return err
				}
				if cutoff != nil && !info.ModTime().Before(*cutoff) {
					continue
				}
				if err := dir.RemoveFile(entry.Name); err != nil {
					return err
				}
			}
			return nil
		}()
		if err != nil {
			return err
		}
	}
	return nil
}

// activeSpool is published only after the start decision and spool are ready.
type activeSpool struct {
	spool       *Spool
	destination string
}

var active atomic.Pointer[activeSpool]

func SetActiveSpool(s *Spool, destination string) {
	if s == nil {
		active.Store(nil)
		return
	}
	active.Store(&activeSpool{s, destination})
}

// QueueActive drops records before the daemon has decided to collect them.
// Like the in-memory queue, this is an accepted best-effort gap.
func QueueActive(e Event) {
	if a := active.Load(); a != nil {
		a.spool.Queue(e, a.destination)
	}
}
func WriteActive(e Event, destination string) error {
	if a := active.Load(); a != nil {
		return a.spool.WriteNow(e, destination)
	}
	return errors.New("telemetry spool unavailable")
}

// DiscardPendingExisting does not create a spool when collection is disabled.
// PruneExisting prunes an existing spool by age without creating it, for a
// start with collection turned off: events already collected still expire
// with the daemon logs that govern their retention.
func PruneExisting(dataDir string, cutoff time.Time) error {
	return (&Spool{root: filepath.Join(dataDir, "telemetry")}).Prune(cutoff)
}

func DiscardPendingExisting(dataDir, consent string) error {
	return (&Spool{root: filepath.Join(dataDir, "telemetry"), consent: consent}).DiscardPending()
}
