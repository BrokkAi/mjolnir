//go:build unix

package pglocal

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"strconv"
	"syscall"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"golang.org/x/sys/unix"
)

// serverUser is who runs the server's programs: this process's own user, or,
// because PostgreSQL refuses to run as root, an unprivileged one when that is
// root.
type serverUser struct {
	dropped  bool
	uid, gid int
	// owner is whether uid is the data directory's owner, who runs Mjolnir
	// too. All of the server's files are then that user's. Otherwise the
	// server's own files are and nothing else.
	owner bool
}

func findServerUser(dataDir string) (serverUser, error) {
	if os.Geteuid() != 0 {
		return serverUser{}, nil
	}
	info, err := os.Stat(dataDir)
	if err != nil {
		return serverUser{}, err
	}
	if status, ok := info.Sys().(*syscall.Stat_t); ok && status.Uid != 0 {
		// PostgreSQL wants a user that has a name. In a container the owner
		// can be one that only the host knows.
		if _, err := user.LookupId(strconv.FormatUint(uint64(status.Uid), 10)); err == nil {
			return serverUser{dropped: true, uid: int(status.Uid), gid: int(status.Gid), owner: true}, nil
		}
	}
	account, err := user.Lookup("nobody")
	if err != nil {
		return serverUser{}, l10n.NewError("PostgreSQL does not run as root, and this computer has no user \"nobody\" to run it as. Run Mjolnir as another user, or name a PostgreSQL server under [database] in config.toml.")
	}
	// macOS gives nobody the number -2, which its interfaces take unsigned.
	uid, uidErr := strconv.ParseInt(account.Uid, 10, 64)
	gid, gidErr := strconv.ParseInt(account.Gid, 10, 64)
	if err := errors.Join(uidErr, gidErr); err != nil {
		return serverUser{}, err
	}
	return serverUser{dropped: true, uid: int(uint32(uid)), gid: int(uint32(gid))}, nil
}

// apply makes command run as the server's user.
func (u serverUser) apply(command *exec.Cmd) error {
	if !u.dropped {
		return nil
	}
	command.SysProcAttr = &syscall.SysProcAttr{
		Credential: &syscall.Credential{Uid: uint32(u.uid), Gid: uint32(u.gid)},
	}
	// The data directory is closed to every user but root. The server may
	// pass through it to its own files and can do nothing else as root. The
	// right takes effect only once a program runs, so a shell that everyone
	// can reach is started first, and enters the directory.
	allowPassage(command.SysProcAttr)
	command.Args = append([]string{"sh", "-c", `cd -- "$0" && exec "$@"`, command.Dir, command.Path}, command.Args[1:]...)
	command.Path, command.Dir = "/bin/sh", "/"
	return nil
}

// started follows the start of a command that apply changed.
func (u serverUser) started() {
	if u.dropped {
		staysReadable()
	}
}

func (u serverUser) own(path string) error {
	if !u.dropped {
		return nil
	}
	if err := os.Lchown(path, u.uid, u.gid); err != nil {
		return fmt.Errorf("give the private PostgreSQL server its files: %w", err)
	}
	return nil
}

// giveAll gives the owner of the data directory what this process made beside
// the servers' own files in root.
func (u serverUser) giveAll(root string) error {
	if !u.owner {
		return nil
	}
	return filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
		if err == nil {
			err = u.own(path)
		}
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		if err == nil && entry.IsDir() && entry.Name() == clusterDirectory {
			return fs.SkipDir
		}
		return err
	})
}

func (u serverUser) makeDirectory(path string) error {
	if err := os.Mkdir(path, 0o700); err != nil && !errors.Is(err, fs.ErrExist) {
		return err
	}
	return u.own(path)
}

func (u serverUser) writeFile(path, contents string) error {
	if err := os.WriteFile(path, []byte(contents), 0o600); err != nil {
		return err
	}
	return u.own(path)
}

// longestSocketPath is the room for a socket's path in macOS's sockaddr_un,
// the shortest of the systems Mjolnir runs on, less its final NUL.
const longestSocketPath = 103

// socketDirectory is where the server's socket is: beside its databases, or
// in /tmp when that path is too long for a socket.
func (s *Server) socketDirectory() (string, error) {
	directory := filepath.Join(s.directory, socketsName)
	if len(directory)+len("/.s.PGSQL.5432") > longestSocketPath {
		resolved, err := core.Canonicalize(s.directory)
		if err != nil {
			return "", err
		}
		digest := sha256.Sum256([]byte(resolved))
		uid := os.Geteuid()
		if s.user.owner {
			uid = s.user.uid
		}
		directory = fmt.Sprintf("/tmp/mj-postgres-%d-%s", uid, hex.EncodeToString(digest[:8]))
	}
	return directory, nil
}

// prepareSockets makes the socket's directory. /tmp is open to everyone, so a
// directory that is there already must be the server's own.
func (s *Server) prepareSockets() error {
	directory, err := s.socketDirectory()
	if err != nil {
		return err
	}
	if err := s.user.makeDirectory(directory); err != nil {
		return err
	}
	info, err := os.Lstat(directory)
	if err != nil {
		return err
	}
	owner := os.Geteuid()
	if s.user.dropped {
		owner = s.user.uid
	}
	mode := info.Mode().Perm()
	if mode != 0o700 && info.IsDir() && filepath.Dir(directory) == s.directory {
		// It is one of a data directory that was restored or copied, as in
		// adoptCluster.
		if err := os.Chmod(directory, 0o700); err != nil {
			return err
		}
		mode = 0o700
	}
	status, ok := info.Sys().(*syscall.Stat_t)
	if !info.IsDir() || mode != 0o700 || !ok || status.Uid != uint32(owner) {
		return fmt.Errorf("%s does not belong to the private PostgreSQL server; remove it", directory)
	}
	return nil
}

// adoptCluster gives the databases the owner and mode PostgreSQL insists on.
// A data directory restored from a backup, or copied, may have lost both.
func (s *Server) adoptCluster() error {
	cluster := s.cluster()
	info, err := os.Stat(cluster)
	if err != nil {
		return err
	}
	if info.Mode().Perm() != 0o700 {
		if err := os.Chmod(cluster, 0o700); err != nil {
			return err
		}
	}
	status, ok := info.Sys().(*syscall.Stat_t)
	if !s.user.dropped || !ok || status.Uid == uint32(s.user.uid) {
		return nil
	}
	// The cluster itself is last: while it has the old owner, a start that
	// was cut short begins again.
	if err := filepath.WalkDir(cluster, func(path string, _ fs.DirEntry, err error) error {
		if err != nil || path == cluster {
			return err
		}
		return s.user.own(path)
	}); err != nil {
		return err
	}
	return s.user.own(cluster)
}

// launch starts the server and waits until it answers or has ended.
func (s *Server) launch(ctx context.Context, log string) error {
	if err := s.prepareSockets(); err != nil {
		return err
	}
	if err := s.adoptCluster(); err != nil {
		return err
	}
	// pg_ctl puts the server in a session of its own, so it outlives this
	// process and its terminal. Ending pg_ctl would therefore leave a server
	// behind: when ctx ends, the server is stopped, and pg_ctl sees that.
	started, watched := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(watched)
		select {
		case <-started:
			return
		case <-ctx.Done():
		}
		for {
			if err := s.stop(false); err != nil {
				slog.Warn("could not stop the private PostgreSQL server while it was starting; trying again", "error", err)
			}
			select {
			case <-started:
				return
			case <-time.After(50 * time.Millisecond):
			}
		}
	}()
	output, err := s.run(context.WithoutCancel(ctx), "pg_ctl", "start", "--wait", "--silent", "--timeout="+noTimeout, "--pgdata="+s.cluster(), "--log="+log)
	close(started)
	<-watched
	if err != nil {
		return err
	}
	if ctx.Err() != nil {
		return errors.Join(ctx.Err(), s.stop(true))
	}
	if !output.Status.Success() {
		return errors.New(programFailure(output))
	}
	return nil
}

// processExists reports whether some process has the number.
func processExists(pid int) bool { return !errors.Is(syscall.Kill(pid, 0), syscall.ESRCH) }

// freeSpace is how many bytes this user can still write in directory.
func freeSpace(directory string) (uint64, error) {
	var stat unix.Statfs_t
	if err := unix.Statfs(directory, &stat); err != nil {
		return 0, fmt.Errorf("ask how much space is free in %s: %w", directory, err)
	}
	return stat.Bavail * uint64(stat.Bsize), nil
}
