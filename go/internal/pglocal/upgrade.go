// Moving a private server to a newer major version of PostgreSQL, whose
// programs do not read the files of an older one.
//
// The new server is made beside the old one, in <major>.new, and filled while
// the old one runs. Renaming its directory to <major> is what switches: before
// that the old server is the one in use, and after it the new one. The old
// one's directory stays for a while, as a backup.

package pglocal

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/harnessinstall"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
)

const (
	// replacedMark is written in an old server's directory once a newer one
	// is in use.
	replacedMark = "replaced"
	// failedMark, after a major version, names the release of Mjolnir whose
	// upgrade to it failed.
	failedMark = ".failed"
	// keepReplaced is how long the old server's directory stays.
	keepReplaced = 7 * 24 * time.Hour
)

// Upgrade moves the server to the major version that a new one would get, if
// that is a newer one. fill puts everything into the new server, whose address
// it is given. The caller is the only one that writes to the old server, closes
// it afterwards, and opens the data directory's server again.
//
// An upgrade that fails leaves the old server in use. One that failed while it
// filled the new server is tried again only by another release of Mjolnir.
func (s *Server) Upgrade(ctx context.Context, progress func(l10n.Message), fill func(address string) error) (upgraded bool, err error) {
	programs, err := harnessinstall.EnsurePostgresPrograms(ctx, installEnvironment(), 0, progress)
	if err != nil {
		return false, err
	}
	defer programs.Release()
	if programs.Major <= s.programs.Major {
		return false, nil
	}
	started, final := time.Now(), filepath.Join(s.root, strconv.Itoa(programs.Major))
	failed := final + failedMark
	if release, err := os.ReadFile(failed); err == nil && strings.TrimSpace(string(release)) == core.PackageVersion {
		return false, nil
	}
	size, err := directorySize(s.cluster())
	if err != nil {
		return false, err
	}
	// The old server's files stay, and the same content takes no more space
	// in the new one.
	if free, err := freeSpace(s.root); err != nil {
		return false, err
	} else if free < size {
		return false, l10n.NewError("there is too little free space in %s: the upgrade needs %s", s.root, core.FormatBytes(size))
	}
	defer func() {
		if err != nil && ctx.Err() == nil {
			err = errors.Join(err, core.AtomicWrite(failed, []byte(core.PackageVersion+"\n")))
		}
	}()
	if progress != nil {
		progress(l10n.Msg("Upgrading the database server from PostgreSQL %d to %d.", s.programs.Major, programs.Major))
	}
	next := &Server{root: s.root, directory: final + unfinished, programs: programs, user: s.user, password: s.password}
	if err := next.createAt(ctx, next.directory); err != nil {
		return false, err
	}
	defer func() {
		if !upgraded {
			err = errors.Join(err, core.RemoveDirAllChecked(next.directory))
		}
	}()
	if err := next.share(); err != nil {
		return false, err
	}
	err = next.filled(ctx, fill)
	next.inUse.Drop()
	if err != nil {
		return false, err
	}
	if err := os.Rename(next.directory, final); err != nil {
		return false, err
	}
	slog.Info("upgraded the private PostgreSQL server", "from", s.programs.Major, "to", programs.Major, "elapsed", time.Since(started))
	return true, nil
}

// filled runs the new server while fill fills it, and leaves it stopped.
func (s *Server) filled(ctx context.Context, fill func(address string) error) error {
	if err := s.start(ctx); err != nil {
		return err
	}
	address, err := s.URL()
	if err == nil {
		err = fill(address)
	}
	return errors.Join(err, s.stop(true))
}

// RemoveReplaced removes the databases that a newer server's replaced a week
// ago. It is called each time the store is taken.
func (s *Server) RemoveReplaced() error {
	entries, err := os.ReadDir(s.root)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		major, err := strconv.Atoi(entry.Name())
		if err != nil || major >= s.programs.Major {
			continue
		}
		old := filepath.Join(s.root, entry.Name())
		mark, err := os.Stat(filepath.Join(old, replacedMark))
		if errors.Is(err, fs.ErrNotExist) {
			// This is the first use of the newer one.
			if err := os.WriteFile(filepath.Join(old, replacedMark), nil, 0o600); err != nil {
				return err
			}
			continue
		}
		if err != nil {
			return err
		}
		if time.Since(mark.ModTime()) < keepReplaced {
			continue
		}
		if err := core.RemoveDirAllChecked(old); err != nil {
			return fmt.Errorf("remove the database of PostgreSQL %d: %w", major, err)
		}
		slog.Info("removed the replaced PostgreSQL database", "version", major, "path", old)
	}
	return nil
}

func directorySize(directory string) (uint64, error) {
	var total uint64
	err := filepath.WalkDir(directory, func(_ string, entry fs.DirEntry, err error) error {
		if err == nil && !entry.IsDir() {
			var info fs.FileInfo
			if info, err = entry.Info(); err == nil {
				total += uint64(info.Size())
			}
		}
		// The running server adds and removes files.
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		return err
	})
	return total, err
}
