// Package pglocal runs Mjolnir's private PostgreSQL server: the one an
// installation uses when nobody has named another.
//
// The server belongs to one data directory, and everything of it is under
// DataLayout.Postgres(). It takes no network connection: it listens on a
// socket in a directory only its user can enter (on Windows, on the loopback
// address), and asks for a generated password even there.
//
// No process supervises it. Each process that uses the store holds the in-use
// lock shared; the first one finds the server stopped and starts it, and the
// last one to leave, which is the one that can take that lock exclusively,
// stops it. Both decide under the control lock, so a start and a stop cannot
// cross. The server is therefore not a child of the daemon: one daemon can
// replace another while it runs.
package pglocal

import (
	"cmp"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"math"
	"net"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/harnessinstall"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
)

const (
	// role owns the databases. initdb makes it the server's superuser.
	role = "mjolnir"
	// unixPort only names the socket file; a directory holds one server.
	unixPort = 5432

	// Of the data directory's servers together:
	passwordFile = "password"
	controlLock  = "control.lock"

	// Of one server, in the directory named for its major version. A server
	// cannot read the databases of another major version, so each has its
	// own, and while one is replaced both run:
	clusterDirectory = "data"
	socketsName      = "run"
	inUseLock        = "in-use.lock"
	portFile         = "port"
	serverLog        = "server.log"
	// stoppingMark is there from before a server is told to stop until the
	// next one starts.
	stoppingMark = "stopping"

	settingsFile = "mjolnir.conf"
	// unfinished marks the directory of a server that is being made.
	unfinished = ".new"

	programOutput = 1024 * 1024
)

// Server is a running private server that this process uses.
type Server struct {
	// root is DataLayout.Postgres, and directory this server's part of it.
	root, directory string
	programs        *harnessinstall.PostgresPrograms
	inUse           *core.FileLock
	user            serverUser
	password        string
	// running keeps the programs of an older release in the cache while the
	// server runs from them.
	running *core.FileLock

	// mu serializes this process's Ensure and Close.
	mu     sync.Mutex
	closed bool
}

// Exists reports whether a data directory has a private server's database.
func Exists(dataDir string) (bool, error) {
	major, err := newestMajor(core.DataLayoutAt(dataDir).Postgres())
	return major != 0, err
}

// Open starts the private server of a data directory unless it runs already,
// after creating it the first time, and uses it until Close. progress hears
// what takes long.
func Open(ctx context.Context, dataDir string, progress func(l10n.Message)) (*Server, error) {
	return OpenMajor(ctx, dataDir, 0, progress)
}

// OpenMajor is Open that creates a server of the given major version, as an
// earlier release of Mjolnir did.
func OpenMajor(ctx context.Context, dataDir string, create int, progress func(l10n.Message)) (*Server, error) {
	return open(ctx, dataDir, progress, func(major int) (*harnessinstall.PostgresPrograms, error) {
		return harnessinstall.EnsurePostgresPrograms(ctx, installEnvironment(), cmp.Or(major, create), progress)
	})
}

func open(ctx context.Context, dataDir string, progress func(l10n.Message), find func(major int) (*harnessinstall.PostgresPrograms, error)) (_ *Server, err error) {
	root := core.DataLayoutAt(dataDir).Postgres()
	if err := core.CreateOwnerOnlyDirectory(dataDir); err != nil {
		return nil, err
	}
	if err := core.CreateOwnerOnlyDirectory(root); err != nil {
		return nil, err
	}
	user, err := findServerUser(dataDir)
	if err != nil {
		return nil, err
	}
	defer func() { err = errors.Join(err, user.giveAll(root)) }()
	control, err := lockControl(ctx, root)
	if err != nil {
		return nil, err
	}
	defer control.Drop()
	major, err := newestMajor(root)
	if err != nil {
		return nil, err
	}
	programs, err := find(major)
	if err != nil {
		return nil, err
	}
	s := newServer(root, programs.Major, user)
	s.programs = programs
	defer func() {
		if err != nil {
			s.abandon()
		}
	}()
	if err := s.stopOthers(ctx); err != nil {
		return nil, err
	}
	if major == 0 {
		if progress != nil {
			progress(l10n.Msg("Creating the database."))
		}
		if err := s.create(ctx); err != nil {
			return nil, err
		}
	}
	if err := s.use(ctx); err != nil {
		return nil, err
	}
	return s, nil
}

func newServer(root string, major int, user serverUser) *Server {
	return &Server{root: root, directory: filepath.Join(root, strconv.Itoa(major)), user: user}
}

// servers is the servers in root: the one in use, older ones that it has
// replaced, and one that an upgrade was making.
func servers(root string, user serverUser) ([]*Server, error) {
	entries, err := os.ReadDir(root)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	var found []*Server
	for _, entry := range entries {
		if _, err := strconv.Atoi(strings.TrimSuffix(entry.Name(), unfinished)); err == nil && entry.IsDir() {
			found = append(found, &Server{root: root, directory: filepath.Join(root, entry.Name()), user: user})
		}
	}
	return found, nil
}

// stopOthers stops the servers that an upgrade which was cut short left
// running, unless their user is still there. The caller holds the control
// lock.
func (s *Server) stopOthers(ctx context.Context) error {
	others, err := servers(s.root, s.user)
	if err != nil {
		return err
	}
	for _, other := range others {
		if other.directory == s.directory || !other.runs(ctx) {
			continue
		}
		other.programs = s.programs
		if err := other.stopUnused(true); err != nil {
			return err
		}
	}
	return nil
}

// abandon ends the use of a server that Open could not start.
func (s *Server) abandon() {
	if s.inUse != nil {
		s.inUse.Drop()
	}
	if s.running != nil {
		s.running.Drop()
	}
	s.programs.Release()
}

// use marks the server as in use and starts it. The caller holds the control
// lock.
func (s *Server) use(ctx context.Context) error {
	if err := s.share(); err != nil {
		return err
	}
	password, err := os.ReadFile(filepath.Join(s.root, passwordFile))
	if err != nil {
		return fmt.Errorf("read the private PostgreSQL server's password: %w", err)
	}
	s.password = strings.TrimSpace(string(password))
	return s.start(ctx)
}

// share takes this process's part of the in-use lock. Only a process that
// holds the control lock, as the caller does, asks for all of it.
func (s *Server) share() error {
	file, err := os.OpenFile(filepath.Join(s.directory, inUseLock), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return err
	}
	locked, err := core.TryLockFile(file, true)
	if err != nil || !locked {
		_ = file.Close()
		return fmt.Errorf("mark the private PostgreSQL server as in use: %w", errors.Join(err, errUnlessLocked(locked)))
	}
	s.inUse = core.NewFileLock(file)
	return nil
}

func errUnlessLocked(locked bool) error {
	if locked {
		return nil
	}
	return errors.New("another process holds the lock")
}

// Program is the path of one of the programs that came with the server.
func (s *Server) Program(name string) string { return s.programs.Program(name) }

// URL is how to connect to it. It holds the password.
func (s *Server) URL() (string, error) {
	address := url.URL{Scheme: "postgres", User: url.UserPassword(role, s.password), Path: "/postgres"}
	// A program that took the server's address could otherwise ask for the
	// password in the clear.
	query := url.Values{"require_auth": {"scram-sha-256"}, "sslmode": {"disable"}}
	if runtime.GOOS == "windows" {
		port, err := s.savedPort()
		if err != nil {
			return "", err
		}
		address.Host = net.JoinHostPort("127.0.0.1", strconv.Itoa(port))
	} else {
		sockets, err := s.socketDirectory()
		if err != nil {
			return "", err
		}
		query.Set("host", sockets)
		query.Set("port", strconv.Itoa(unixPort))
	}
	address.RawQuery = query.Encode()
	return address.String(), nil
}

// Ensure starts the server again if it stopped, as it does when the system
// kills it for memory.
func (s *Server) Ensure(ctx context.Context) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed || s.runs(ctx) && s.answers(ctx) {
		return nil
	}
	control, err := lockControl(ctx, s.root)
	if err != nil {
		return err
	}
	defer control.Drop()
	return errors.Join(s.start(ctx), s.user.giveAll(s.root))
}

// Close ends this process's use of the server and stops it when no other
// process uses it. The caller has closed its connections. It waits until the
// server has stopped, so that its files are at rest.
func (s *Server) Close() error { return s.close(true) }

// Leave is Close without the wait, for a process that has to end soon.
func (s *Server) Leave() error { return s.close(false) }

func (s *Server) close(wait bool) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return nil
	}
	s.closed = true
	defer s.abandon()
	control, err := lockControl(context.Background(), s.root)
	if err != nil {
		return err
	}
	defer control.Drop()
	s.inUse.Drop()
	return errors.Join(s.stopUnused(wait), s.user.giveAll(s.root))
}

// stopUnused stops the server unless a process uses it. The caller holds the
// control lock and not the in-use lock.
func (s *Server) stopUnused(wait bool) error {
	unused, alone, err := core.TryAcquireFileLock(filepath.Join(s.directory, inUseLock))
	if err != nil || !alone {
		return err
	}
	defer unused.Drop()
	// A server that is stopping still takes connections, to refuse them. The
	// mark tells the next user to wait for its end.
	mark := filepath.Join(s.directory, stoppingMark)
	if err := os.WriteFile(mark, nil, 0o600); err != nil {
		return err
	}
	return s.stop(wait)
}

// stop tells the server to stop and, with wait, waits until it has. It writes
// out everything first, and how long that takes depends on how much there is:
// a process that is done with the server does not have to stay for it.
func (s *Server) stop(wait bool) error {
	if !s.runs(context.Background()) {
		return nil
	}
	started, waiting := time.Now(), "--no-wait"
	if wait {
		waiting = "--wait"
	}
	output, err := s.run(context.Background(), "pg_ctl", "stop", waiting, "--mode=fast", "--timeout="+noTimeout, "--pgdata="+s.cluster())
	if err != nil {
		return fmt.Errorf("stop the private PostgreSQL server: %w", err)
	}
	if !output.Status.Success() && s.runs(context.Background()) {
		return fmt.Errorf("stop the private PostgreSQL server: %s", programFailure(output))
	}
	if wait {
		slog.Info("stopped the private PostgreSQL server", "elapsed", time.Since(started))
	} else {
		slog.Info("told the private PostgreSQL server to stop")
	}
	return nil
}

// noTimeout is pg_ctl's wait in seconds where the work, not the clock, says
// when it is done; pg_ctl still returns at once when the server has died. It
// takes a 32-bit number, and multiplies it by ten.
const noTimeout = "100000000"

// lockControl takes the right to start or stop the server.
func lockControl(ctx context.Context, root string) (*core.FileLock, error) {
	file, err := os.OpenFile(filepath.Join(root, controlLock), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	lock, err := core.AcquireFileLockCancellable(file, func() bool { return ctx.Err() != nil })
	if err != nil {
		_ = file.Close()
		return nil, fmt.Errorf("wait for the private PostgreSQL server: %w", err)
	}
	return lock, nil
}

// cluster is the directory with the databases.
func (s *Server) cluster() string { return filepath.Join(s.directory, clusterDirectory) }

// newestMajor is the major version of the server in root, 0 without one.
// Where a newer one has replaced an older one, the older is only a backup.
func newestMajor(root string) (int, error) {
	entries, err := os.ReadDir(root)
	if errors.Is(err, fs.ErrNotExist) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	newest := 0
	for _, entry := range entries {
		if major, err := strconv.Atoi(entry.Name()); err == nil && entry.IsDir() {
			newest = max(newest, major)
		}
	}
	return newest, nil
}

// ensurePassword makes the password of the data directory's servers once.
func ensurePassword(root string) error {
	path := filepath.Join(root, passwordFile)
	if _, err := os.Stat(path); err == nil || !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	password := make([]byte, 32)
	if _, err := rand.Read(password); err != nil {
		return err
	}
	if err := core.AtomicWrite(path, []byte(hex.EncodeToString(password)+"\n")); err != nil {
		return fmt.Errorf("write the private PostgreSQL server's password: %w", err)
	}
	return nil
}

// create makes an empty database. It appears under its name once it is whole.
func (s *Server) create(ctx context.Context) error {
	staging := s.directory + unfinished
	if err := s.createAt(ctx, staging); err != nil {
		return err
	}
	return os.Rename(staging, s.directory)
}

func (s *Server) createAt(ctx context.Context, directory string) error {
	started := time.Now()
	if err := ensurePassword(s.root); err != nil {
		return err
	}
	if err := core.RemoveDirAllChecked(directory); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("remove an unfinished database: %w", err)
	}
	if err := core.CreateOwnerOnlyDirectory(directory); err != nil {
		return err
	}
	if err := s.user.giveAll(s.root); err != nil {
		return err
	}
	cluster := filepath.Join(directory, clusterDirectory)
	if err := s.user.makeDirectory(cluster); err != nil {
		return err
	}
	// The store compares and sorts text by its bytes ("C"), and folds case by
	// Unicode's rules wherever the server does it.
	locale := []string{"--locale=C"}
	if s.programs.Major >= 17 {
		locale = append(locale, "--locale-provider=builtin", "--builtin-locale=C.UTF-8")
	}
	output, err := s.run(ctx, "initdb", append([]string{
		"--pgdata=" + cluster, "--username=" + role, "--pwfile=" + filepath.Join(s.root, passwordFile),
		"--auth=scram-sha-256", "--encoding=UTF8",
	}, locale...)...)
	if err != nil {
		return fmt.Errorf("create the private PostgreSQL database: %w", err)
	}
	if !output.Status.Success() {
		return fmt.Errorf("create the private PostgreSQL database: %s", programFailure(output))
	}
	main, err := os.OpenFile(filepath.Join(cluster, "postgresql.conf"), os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		return err
	}
	_, err = main.WriteString("\n# Mjolnir rewrites this file each time it starts the server.\ninclude = '" + settingsFile + "'\n")
	if err := errors.Join(err, main.Close()); err != nil {
		return fmt.Errorf("configure the private PostgreSQL server: %w", err)
	}
	slog.Info("created the private PostgreSQL database",
		"version", s.programs.Major, "path", directory, "elapsed", time.Since(started))
	return nil
}

// settings is what Mjolnir's server does differently from a general one.
func (s *Server) settings() (string, error) {
	var settings strings.Builder
	set := func(name, value string) {
		fmt.Fprintf(&settings, "%s = '%s'\n", name, strings.ReplaceAll(value, "'", "''"))
	}
	if runtime.GOOS == "windows" {
		port, err := s.savedPort()
		if err != nil {
			return "", err
		}
		set("listen_addresses", "127.0.0.1")
		set("port", strconv.Itoa(port))
	} else {
		sockets, err := s.socketDirectory()
		if err != nil {
			return "", err
		}
		set("listen_addresses", "")
		set("port", strconv.Itoa(unixPort))
		set("unix_socket_directories", `"`+strings.ReplaceAll(sockets, `"`, `""`)+`"`)
		set("unix_socket_permissions", "0700")
	}
	if runtime.GOOS == "linux" {
		// A container's /dev/shm is often too small for parallel queries;
		// files in the cluster directory always work.
		set("dynamic_shared_memory_type", "mmap")
	}
	set("cluster_name", "mjolnir")
	// No replica reads the log, so it need not describe what only a replica
	// would need.
	set("wal_level", "minimal")
	set("max_wal_senders", "0")
	set("max_wal_size", "256MB")
	// The store's queries are short; compiling them takes longer.
	set("jit", "off")
	set("timezone", "UTC")
	set("log_timezone", "UTC")
	// The log is for a person who looks for a failure. It must not repeat
	// what the store holds: no statements, and no values from an error's
	// details.
	set("log_min_messages", "warning")
	set("log_min_error_statement", "panic")
	set("log_error_verbosity", "terse")
	set("log_checkpoints", "off")
	return settings.String(), nil
}

// answers reports whether a server takes connections at this one's address.
func (s *Server) answers(ctx context.Context) bool {
	network, address := "unix", ""
	if runtime.GOOS == "windows" {
		port, err := s.savedPort()
		if err != nil {
			return false
		}
		network, address = "tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(port))
	} else {
		sockets, err := s.socketDirectory()
		if err != nil {
			return false
		}
		address = filepath.Join(sockets, fmt.Sprintf(".s.PGSQL.%d", unixPort))
	}
	var dialer net.Dialer
	connection, err := dialer.DialContext(ctx, network, address)
	if err != nil {
		return false
	}
	_ = connection.Close()
	return true
}

// start starts the server unless it runs. The caller holds the control lock.
func (s *Server) start(ctx context.Context) error {
	mark := filepath.Join(s.directory, stoppingMark)
	if _, err := os.Stat(mark); err == nil {
		if err := s.stop(true); err != nil {
			return err
		}
		if err := os.Remove(mark); err != nil {
			return err
		}
	}
	if s.runs(ctx) {
		if err := s.awaitAnswer(ctx); err != nil {
			return err
		}
	}
	if s.runs(ctx) {
		programs := s.runningPrograms()
		if programs == "" || programs == s.programs.Bin {
			return nil
		}
		// A newer release of Mjolnir brought newer programs. A process of the
		// older one that still uses the server keeps it for now.
		unused, alone, err := s.soleUser()
		if err != nil {
			return err
		}
		if !alone {
			s.running, err = harnessinstall.LeasePostgresPrograms(programs)
			return err
		}
		err = s.stop(true)
		if err := errors.Join(err, unused()); err != nil {
			return err
		}
	}
	started := time.Now()
	if err := s.removeStalePidFile(); err != nil {
		return err
	}
	if runtime.GOOS == "windows" {
		if err := s.choosePort(); err != nil {
			return err
		}
	}
	settings, err := s.settings()
	if err != nil {
		return err
	}
	if err := s.user.writeFile(filepath.Join(s.cluster(), settingsFile), settings); err != nil {
		return fmt.Errorf("configure the private PostgreSQL server: %w", err)
	}
	log := filepath.Join(s.directory, serverLog)
	// One earlier log is kept: the failure of the server that stopped.
	if err := os.Rename(log, log+".1"); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	if err := s.user.writeFile(log, ""); err != nil {
		return err
	}
	if err := s.launch(ctx, log); err != nil {
		if ctx.Err() != nil {
			return fmt.Errorf("start the private PostgreSQL server: %w", context.Cause(ctx))
		}
		return l10n.NewError("The private PostgreSQL server did not start: %s. Its log is %s.", lastFailure(log, err), log)
	}
	slog.Info("started the private PostgreSQL server", "version", s.programs.Major, "elapsed", time.Since(started))
	return nil
}

// soleUser trades this process's shared use for an exclusive one, if it is
// the only user, until the returned function trades it back.
func (s *Server) soleUser() (back func() error, alone bool, err error) {
	s.inUse.Drop()
	lock, alone, err := core.TryAcquireFileLock(filepath.Join(s.directory, inUseLock))
	if err != nil || !alone {
		return nil, false, errors.Join(err, s.share())
	}
	return func() error {
		lock.Drop()
		return s.share()
	}, true, nil
}

// runningPrograms is the directory of the programs that the running server was
// started from, empty when it is not known. The server records its command
// line in postmaster.opts.
func (s *Server) runningPrograms() string {
	options, err := os.ReadFile(filepath.Join(s.cluster(), "postmaster.opts"))
	if err != nil {
		return ""
	}
	program, _, _ := strings.Cut(string(options), ` "`)
	directory := filepath.Dir(filepath.FromSlash(strings.TrimSpace(program)))
	if resolved, err := core.EvalSymlinks(s.programs.Bin); err == nil && resolved == directory {
		return s.programs.Bin
	}
	return directory
}

// postmaster is what is known of the process that postmaster.pid names.
type postmaster int

const (
	// postmasterUnknown is a process that this one may not look at, or one
	// that tells nothing.
	postmasterUnknown postmaster = iota
	// postmasterNone is no number, or one that no process has.
	postmasterNone
	// postmasterOther is a process that has the number now, as happens when a
	// computer or a container starts again.
	postmasterOther
	// postmasterOurs is the server.
	postmasterOurs
)

func (s *Server) postmaster() postmaster {
	contents, err := os.ReadFile(filepath.Join(s.cluster(), "postmaster.pid"))
	if errors.Is(err, fs.ErrNotExist) {
		return postmasterNone
	}
	if err != nil {
		return postmasterUnknown
	}
	line, _, _ := strings.Cut(string(contents), "\n")
	pid, err := strconv.ParseUint(strings.TrimSpace(line), 10, 32)
	if err != nil || pid == 0 {
		return postmasterUnknown
	}
	if !processExists(int(pid)) {
		return postmasterNone
	}
	arguments, known := core.ProcessCommandLine(uint32(pid))
	if !known {
		return postmasterUnknown
	}
	// pg_ctl names the cluster in an argument: postgres -D <cluster>.
	if len(arguments) == 0 || !strings.Contains(filepath.Base(arguments[0]), "postgres") {
		return postmasterOther
	}
	at := slices.Index(arguments, "-D")
	if at < 0 || at+1 == len(arguments) {
		return postmasterOther
	}
	theirs, err := os.Stat(arguments[at+1])
	if err != nil {
		// Its directory was renamed, or is out of this process's sight.
		return postmasterUnknown
	}
	ours, err := os.Stat(s.cluster())
	switch {
	case err != nil:
		return postmasterUnknown
	case os.SameFile(theirs, ours):
		return postmasterOurs
	}
	return postmasterOther
}

// runs reports whether the server's process is there, whether it answers yet
// or not.
func (s *Server) runs(ctx context.Context) bool {
	switch s.postmaster() {
	case postmasterOurs:
		return true
	case postmasterUnknown:
		return s.answers(ctx)
	case postmasterNone, postmasterOther:
	}
	// The socket is in a directory that only this server uses, so whatever
	// answers there is it, perhaps in another container. A port on Windows
	// can be any program's.
	return runtime.GOOS != "windows" && s.answers(ctx)
}

// awaitAnswer waits while the server's process is there and does not answer:
// a start that nobody waited for goes on by itself.
func (s *Server) awaitAnswer(ctx context.Context) error {
	for s.runs(ctx) && !s.answers(ctx) {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(50 * time.Millisecond):
		}
	}
	return nil
}

// removeStalePidFile removes the mark of a server that ended without removing
// it, if its process number now belongs to another program. PostgreSQL sees
// only that some process has the number, and would refuse to start.
func (s *Server) removeStalePidFile() error {
	if s.postmaster() != postmasterOther {
		return nil
	}
	slog.Info("the private PostgreSQL server had stopped without saying so; starting it again")
	return os.Remove(filepath.Join(s.cluster(), "postmaster.pid"))
}

// run runs one of the server's programs to its end.
func (s *Server) run(ctx context.Context, name string, args ...string) (core.ProcessOutput, error) {
	command, err := s.command(name, args...)
	if err != nil {
		return core.ProcessOutput{}, err
	}
	return core.RunBoundedObserved(ctx, command, programOutput, time.Duration(math.MaxInt64), func(int) { s.user.started() })
}

func (s *Server) command(name string, args ...string) (*exec.Cmd, error) {
	command := s.programs.Command(name, args, serverEnvironment())
	// The server's user may not be able to enter this process's directory.
	command.Dir = s.root
	return command, s.user.apply(command)
}

func programFailure(output core.ProcessOutput) string {
	text := strings.TrimSpace(string(output.Stderr))
	if text == "" {
		text = strings.TrimSpace(string(output.Stdout))
	}
	return text
}

// lastFailure is what the server's log says it stopped for, or err.
func lastFailure(log string, err error) string {
	contents, readErr := os.ReadFile(log)
	if readErr == nil {
		lines := strings.Split(strings.TrimSpace(string(contents)), "\n")
		for index := len(lines) - 1; index >= 0; index-- {
			if _, reason, ok := strings.Cut(lines[index], "FATAL:"); ok {
				return strings.TrimSpace(reason)
			}
		}
	}
	return err.Error()
}

// serverEnvironment is what the server's programs see of this process's
// environment, which can hold keys and PostgreSQL client settings.
func serverEnvironment() map[string]string {
	environment := map[string]string{"LC_ALL": "C", "TZ": "UTC"}
	names := []string{"PATH"}
	if runtime.GOOS == "windows" {
		names = []string{"PATH", "SystemRoot", "SystemDrive", "windir", "ComSpec", "TEMP", "TMP", "USERPROFILE", "PATHEXT"}
	}
	for _, name := range names {
		if value, ok := os.LookupEnv(name); ok {
			environment[name] = value
		}
	}
	return environment
}

// installEnvironment is what the download of the programs sees: where the
// cache is, and through which proxy to fetch.
func installEnvironment() map[string]string {
	environment := map[string]string{}
	for _, entry := range os.Environ() {
		if name, value, ok := strings.Cut(entry, "="); ok {
			environment[name] = value
		}
	}
	if environment["HOME"] == "" {
		if home, ok := core.UserHome(); ok {
			environment["HOME"] = home
		}
	}
	return environment
}

// savedPort is the loopback port of the server on Windows.
func (s *Server) savedPort() (int, error) {
	contents, err := os.ReadFile(filepath.Join(s.directory, portFile))
	if errors.Is(err, fs.ErrNotExist) {
		return 0, errors.New("the private PostgreSQL server has no port yet")
	}
	if err != nil {
		return 0, err
	}
	return strconv.Atoi(strings.TrimSpace(string(contents)))
}

// choosePort keeps the server's port while it is free, and takes another when
// some other program has it.
func (s *Server) choosePort() error {
	port, _ := s.savedPort()
	listener, err := net.Listen("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(port)))
	if err != nil && port != 0 {
		listener, err = net.Listen("tcp", "127.0.0.1:0")
	}
	if err != nil {
		return fmt.Errorf("find a port for the private PostgreSQL server: %w", err)
	}
	chosen := listener.Addr().(*net.TCPAddr).Port
	if err := listener.Close(); err != nil {
		return err
	}
	if chosen == port {
		return nil
	}
	return core.AtomicWrite(filepath.Join(s.directory, portFile), []byte(strconv.Itoa(chosen)+"\n"))
}

// StopUnused stops the private server of a data directory if it runs and no
// process uses it, as after a daemon that was killed.
func StopUnused(ctx context.Context, dataDir string) error {
	root := core.DataLayoutAt(dataDir).Postgres()
	major, err := newestMajor(root)
	if err != nil || major == 0 {
		return err
	}
	user, err := findServerUser(dataDir)
	if err != nil {
		return err
	}
	all, err := servers(root, user)
	if err != nil {
		return err
	}
	if !slices.ContainsFunc(all, func(s *Server) bool { return s.runs(ctx) }) {
		return nil
	}
	programs, err := harnessinstall.EnsurePostgresPrograms(ctx, installEnvironment(), major, nil)
	if err != nil {
		return err
	}
	defer programs.Release()
	control, err := lockControl(ctx, root)
	if err != nil {
		return err
	}
	defer control.Drop()
	for _, s := range all {
		s.programs = programs
		if s.runs(ctx) {
			err = errors.Join(err, s.stopUnused(true))
		}
	}
	return errors.Join(err, user.giveAll(root))
}
