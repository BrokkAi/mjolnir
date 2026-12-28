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
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/core"
)

var eventIDPattern = regexp.MustCompile(`^[0-9a-f]{32}$`)
var spoolDirs = []string{DestinationLocal, DestinationPending, "sent", "rejected"}

type queuedEvent struct {
	event       Event
	destination string
}
type writeRequest struct {
	event       Event
	destination string
	reply       chan error
}

// Spool owns event files and the in-memory queue for log events.
type Spool struct {
	root     string
	consent  string
	failures map[string]map[spoolFailure]bool
	queueMu  sync.Mutex
	queue    []queuedEvent
	wake     chan struct{}
	requests chan writeRequest
}

// SpoolPath is the spool directory under dataDir.
func SpoolPath(dataDir string) string {
	return filepath.Join(dataDir, "telemetry")
}

// OpenSpool creates the private spool directories.
func OpenSpool(dataDir, consent string) (*Spool, error) {
	root := SpoolPath(dataDir)
	if err := core.CreateOwnerOnlyDirectory(root); err != nil {
		return nil, err
	}
	for _, dir := range spoolDirs {
		if err := core.CreateOwnerOnlyDirectory(filepath.Join(root, dir)); err != nil {
			return nil, err
		}
	}
	return &Spool{root: root, consent: consent, wake: make(chan struct{}, 1), requests: make(chan writeRequest)}, nil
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

// writeNow runs only on the spool writer after startup.
func (s *Spool) writeNow(e Event, destination string) (err error) {
	var publishDone func()
	defer func() {
		if publishDone != nil {
			publishDone()
		}
	}()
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
	if hook := publishHook.Load(); hook != nil {
		publishDone = (*hook)()
	}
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

// Run is the sole spool file writer after startup.
func (s *Spool) Run(ctx context.Context) error {
	for {
		select {
		case <-ctx.Done():
			return nil
		case req := <-s.requests:
			req.reply <- s.writeNow(req.event, req.destination)
		case <-s.wake:
			s.queueMu.Lock()
			if len(s.queue) == 0 {
				s.queueMu.Unlock()
				continue
			}
			item := s.queue[0]
			s.queue[0] = queuedEvent{}
			s.queue = s.queue[1:]
			if len(s.queue) != 0 {
				select {
				case s.wake <- struct{}{}:
				default:
				}
			}
			s.queueMu.Unlock()
			_ = s.writeNow(item.event, item.destination)
		}
	}
}

// SetPublishHookForTest installs a hook around the writer's atomic publish.
// The returned function restores the previous hook.
func SetPublishHookForTest(hook func() func()) func() {
	var next *func() func()
	if hook != nil {
		next = &hook
	}
	previous := publishHook.Swap(next)
	return func() { publishHook.Store(previous) }
}

var publishHook atomic.Pointer[func() func()]

// Prune removes retained files older than cutoff, before the writer starts.
func (s *Spool) Prune(cutoff time.Time) error {
	return s.removeFiles([]string{DestinationLocal, "sent", "rejected"}, &cutoff)
}

// DiscardPending removes pending events of every generation but the
// spool's own (all of them when it has none). It goes through confined
// directory handles, so a link in the spool is removed itself and never
// followed. It runs before the writer starts.
func (s *Spool) DiscardPending() error {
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

// activeSpool publishes the spool together with its writer lifetime.
type activeSpool struct {
	spool       *Spool
	destination string
	ctx         context.Context
}

var active atomic.Pointer[activeSpool]

// StartSpool starts and publishes the writer; the returned function stops it.
func StartSpool(ctx context.Context, s *Spool, destination string) context.CancelFunc {
	writerCtx, cancel := context.WithCancel(ctx)
	current := &activeSpool{spool: s, destination: destination, ctx: writerCtx}
	active.Store(current)
	go func() {
		defer func() { active.CompareAndSwap(current, nil); cancel() }()
		defer func() {
			if p := async.CapturePanic(recover()); p != nil {
				slog.Error("telemetry spool writer panicked", "panic", p.Error(), "stack", p.Stack)
			}
		}()
		if err := s.Run(writerCtx); err != nil {
			slog.Warn("telemetry spool stopped", "error", err)
		}
	}()
	return func() { active.CompareAndSwap(current, nil); cancel() }
}

// QueueActive drops records before collection is decided, an accepted gap.
func QueueActive(e Event) {
	if a := active.Load(); a != nil {
		a.spool.Queue(e, a.destination)
	}
}

// WriteActive waits for a crash event to be written, unless either lifetime ends.
func WriteActive(ctx context.Context, e Event, destination string) error {
	a := active.Load()
	if a == nil {
		return errors.New("telemetry spool unavailable")
	}
	req := writeRequest{event: e, destination: destination, reply: make(chan error, 1)}
	select {
	case a.spool.requests <- req:
	case <-ctx.Done():
		return ctx.Err()
	case <-a.ctx.Done():
		return errors.New("telemetry spool stopped")
	}
	select {
	case err := <-req.reply:
		return err
	case <-ctx.Done():
		return ctx.Err()
	case <-a.ctx.Done():
		return errors.New("telemetry spool stopped")
	}
}

// PendingCount counts event files waiting in pending/ without following
// links. A missing spool or pending directory holds no events.
func PendingCount(dataDir string) (int, error) {
	root, err := core.ConfinedDirOpenRoot(SpoolPath(dataDir))
	if err != nil || root == nil {
		return 0, err
	}
	defer root.Close() //nolint:errcheck // read-only directory handle
	pending, err := root.OpenDir(DestinationPending)
	if err != nil || pending == nil {
		return 0, err
	}
	defer pending.Close() //nolint:errcheck // read-only directory handle
	entries, err := pending.Entries()
	if err != nil {
		return 0, err
	}
	count := 0
	for _, entry := range entries {
		if entry.Kind != core.EntryKindDirectory || !ValidConsent(entry.Name) {
			continue
		}
		generation, err := pending.OpenDir(entry.Name)
		if err != nil {
			return 0, err
		}
		if generation == nil {
			continue
		}
		files, err := generation.Entries()
		generation.Close() //nolint:errcheck // read-only directory handle
		if err != nil {
			return 0, err
		}
		for _, file := range files {
			if file.Kind == core.EntryKindFile && isPendingEventFile(file.Name) {
				count++
			}
		}
	}
	return count, nil
}

func isPendingEventFile(name string) bool {
	id, ok := strings.CutSuffix(name, ".json")
	return ok && eventIDPattern.MatchString(id)
}

// DiscardPendingExisting does not create a spool when collection is disabled.
// PruneExisting prunes an existing spool by age without creating it, for a
// start with collection turned off: events already collected still expire
// with the daemon logs that govern their retention.
func PruneExisting(dataDir string, cutoff time.Time) error {
	return (&Spool{root: SpoolPath(dataDir)}).Prune(cutoff)
}

func DiscardPendingExisting(dataDir, consent string) error {
	return (&Spool{root: SpoolPath(dataDir), consent: consent}).DiscardPending()
}
