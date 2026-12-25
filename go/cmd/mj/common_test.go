// Port of mj-cli/tests/common/mod.rs: the fixtures the integration tests that
// run the real `mj` share. A client that starts a daemon in the background
// leaves it owning a temporary store, so the storage is torn down by stopping
// whichever daemon owns it before the directory goes.

package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// daemonOwnerEnv is the variable ownTestDaemons sets, for launchers other
// than an exec.Cmd such as a pseudo console.
const daemonOwnerEnv = "MJ_DAEMON_OWNER_PID"

// ambientVariables are the variables a Mjolnir session exports for the
// default instance, and the ones that select a store or a session. A fixture
// names its own store with MJ_DATA_DIR and MJ_CONFIG_DIR, so none of them may
// reach a child from the session that happens to run the tests.
//
// SESSIONWIKI_DATA moves the session history index out of the store, so one
// the caller exports would have a fixture's daemon write to the caller's.
var ambientVariables = []string{
	"MJ_CONFIG_DIR", "MJ_DATA_DIR", "MJ_INSTANCE", "MJ_SESSION_ID", "MJ_SESSION_BASH_ENV", "MJ_NO_SPLASH",
	"SESSIONWIKI_DATA",
}

// newCommand is exec.Command with this process's environment minus the
// ambient session variables, and in the C locale. The tests read what mj
// prints, so they ask for English: otherwise a Windows machine whose display
// language is French, or a Unix shell with LANG=fr_FR, gets the translated
// interface (l10n.UseEnvironment reads LC_ALL first; a named C locale also
// stops the system's own language from being asked). A test of another
// language sets LC_ALL itself with setEnv.
func newCommand(program string, args ...string) *exec.Cmd {
	command := exec.Command(program, args...)
	command.Env = append(slicesWithout(os.Environ(), append([]string{"LC_ALL"}, ambientVariables...)...), "LC_ALL=C.UTF-8")
	return command
}

// mjCommand is the built `mj` with args (Rust's
// Command::new(env!("CARGO_BIN_EXE_mj"))).
func mjCommand(t testing.TB, args ...string) *exec.Cmd {
	t.Helper()
	return newCommand(mjExecutable(t).executable, args...)
}

// slicesWithout is environment without the named variables.
func slicesWithout(environment []string, names ...string) []string {
	kept := make([]string, 0, len(environment))
	for _, entry := range environment {
		name, _, _ := strings.Cut(entry, "=")
		drop := false
		for _, removed := range names {
			if name == removed {
				drop = true
				break
			}
		}
		if !drop {
			kept = append(kept, entry)
		}
	}
	return kept
}

// setEnv is Command::env: it sets name for the child, replacing any value the
// command already carried.
func setEnv(command *exec.Cmd, name, value string) *exec.Cmd {
	if command.Env == nil {
		command.Env = os.Environ()
	}
	command.Env = append(slicesWithout(command.Env, name), name+"="+value)
	return command
}

// unsetEnv is Command::env_remove.
func unsetEnv(command *exec.Cmd, name string) *exec.Cmd {
	if command.Env == nil {
		command.Env = os.Environ()
	}
	command.Env = slicesWithout(command.Env, name)
	return command
}

// ownTestDaemons makes any daemon started by command own its lifetime
// against this test.
//
// Fixture teardown cannot run when the test process is killed without
// unwinding, so every test daemon also watches this process and exits with
// it. The environment is inherited by the daemon a client spawns.
func ownTestDaemons(command *exec.Cmd) *exec.Cmd {
	// Hard-won: #1524: inherited session identity discarded isolated fixture environments.
	unsetEnv(command, "MJ_SESSION_ID")
	unsetEnv(command, "MJ_SESSION_BASH_ENV")
	return setEnv(command, daemonOwnerEnv, strconv.Itoa(os.Getpid()))
}

// agentIsolation is the environment that keeps an `mj` launched under root
// away from the host's agent homes, commands and credentials. Profile
// discovery reads these on every launch, so every terminal fixture applies
// all of it; a variable missing from one copy is how a fixture leaks host
// credentials. Callers still restrict PATH to the commands their platform
// needs.
type agentIsolation struct {
	set    [][2]string
	remove []string
}

// agentIsolationUnder is AgentIsolation::under.
func agentIsolationUnder(t testing.TB, root string) agentIsolation {
	t.Helper()
	// A host's own Git config must not reach the fixture, and the dashboard
	// asks for a commit author before a new session when the global config
	// has none.
	gitConfig := filepath.Join(root, ".gitconfig")
	if err := os.WriteFile(gitConfig, []byte("[user]\n\tname = Mjolnir Test\n\temail = test@example.invalid\n"), 0o666); err != nil {
		t.Fatalf("write the fixture's global Git config: %v", err)
	}
	return agentIsolation{
		// Rust also limits its Tokio and Rayon pools here
		// (TOKIO_WORKER_THREADS, RAYON_NUM_THREADS); the Go runtime has no
		// such pools and is left alone.
		set: [][2]string{
			{"GIT_CONFIG_GLOBAL", gitConfig},
			{"HOME", root},
			// core.UserHome reads it on Windows.
			{"USERPROFILE", root},
			{"XDG_CONFIG_HOME", filepath.Join(root, "config")},
			{"XDG_DATA_HOME", filepath.Join(root, "data")},
			{"CODEX_HOME", filepath.Join(root, ".codex")},
			{"CLAUDE_CONFIG_DIR", filepath.Join(root, ".claude")},
		},
		// Setup discovers a profile from each harness's home variable
		// (HarnessKind.HomeEnv) and, for a harness with no login of its own,
		// from its API key (HarnessKind.APIKeyVariable). The ones not set
		// above are removed, so a host that exports DEEPSEEK_API_KEY does
		// not give every fixture a DSH profile.
		remove: []string{
			"MJ_BIFROST_BIN", "KIMI_CODE_HOME", "GROK_HOME", "MUSE_HOME",
			"DSH_ACP_DATA_DIR", "MJ_ANTIGRAVITY_HOME", "MINIMAX_DATA_DIR",
			"DEEPSEEK_API_KEY", "MINIMAX_API_KEY",
		},
	}
}

func (a agentIsolation) apply(command *exec.Cmd) {
	for _, entry := range a.set {
		setEnv(command, entry[0], entry[1])
	}
	for _, name := range a.remove {
		unsetEnv(command, name)
	}
}

// daemonStorage owns an implicitly started daemon until its temporary store
// can be removed.
type daemonStorage struct {
	t      testing.TB
	root   string
	config string
	data   string
	closed bool
	// retain is why root must outlive the daemon's stop: something outside the
	// storage still uses it.
	retain string
	// afterStop runs once the daemon is confirmed gone, before the root is
	// removed: work that must not race a daemon still provisioning things.
	afterStop func() error
}

// onceStopped registers work for close to run after the daemon has stopped
// and before root is removed. An error fails the test and keeps root.
func (s *daemonStorage) onceStopped(work func() error) {
	s.afterStop = work
}

// retainRoot keeps root, logs and all, when the storage closes: a test whose
// own cleanup could not remove everything that runs against it (a container
// that still mounts it) must not have the directory deleted under it.
func (s *daemonStorage) retainRoot(reason string) {
	s.retain = reason
}

// claimedRoots are the roots a daemonStorage owns.
var claimedRoots sync.Map

// newTempRoot is a directory for a fixture's storage. A daemonStorage built
// on it removes it, and only after it has stopped the daemon that owns the
// store: one that could not stop the daemon keeps the directory and its logs,
// and removing it under a live writer would erase both. A test that fails
// before it hands the root to a daemonStorage still has it removed.
func newTempRoot(t testing.TB, prefix string) string {
	t.Helper()
	root, err := os.MkdirTemp("", prefix)
	if err != nil {
		t.Fatalf("create test storage: %v", err)
	}
	t.Cleanup(func() {
		if _, owned := claimedRoots.LoadAndDelete(root); !owned {
			_ = os.RemoveAll(root)
		}
	})
	return root
}

// newDaemonStorage tears root down when the test ends: it stops whichever
// daemon owns data first.
func newDaemonStorage(t testing.TB, root, config, data string) *daemonStorage {
	t.Helper()
	claimedRoots.Store(root, struct{}{})
	storage := &daemonStorage{t: t, root: root, config: config, data: data}
	t.Cleanup(storage.close)
	return storage
}

func (s *daemonStorage) path() string { return s.root }

// waitUntilOwned waits until a daemon owns this store.
//
// A client starts its daemon in the background, so a fixture handed to a test
// before that daemon takes the store can be removed while the daemon is still
// starting. The daemon then recreates every directory it needs, leaving
// storage behind that teardown already removed and reported gone.
func (s *daemonStorage) waitUntilOwned(deadline time.Time) bool {
	return s.waitUntilOwnedWhile(deadline, func() {})
}

// waitUntilOwnedWhile is waitUntilOwned, calling poll between checks, for a
// fixture that must keep serving its client while the daemon starts.
func (s *daemonStorage) waitUntilOwnedWhile(deadline time.Time, poll func()) bool {
	// Metadata is published only after the daemon owns the store. Taking the
	// lock to probe startup can instead lock out that daemon's one admission
	// attempt, making an otherwise isolated fixture fail.
	metadata := filepath.Join(s.data, "daemon.json")
	for {
		poll()
		if pid, ok := s.daemonPID(metadata); ok && processExists(pid) {
			return true
		}
		if !time.Now().Before(deadline) {
			return false
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// stopWriter stops whichever daemon owns this store, so the storage can be
// removed.
//
// Three facts about daemon startup shape this. It locks the store before it
// publishes `daemon.json`, it publishes that metadata before it starts
// listening, and a stop request needs both. A fixture torn down inside either
// window must keep asking rather than give up once: a daemon left running
// holds the store until this test process exits, which leaked one storage
// directory for every interrupted test.
func (s *daemonStorage) stopWriter() error {
	deadline := time.Now().Add(30 * time.Second)
	metadata := filepath.Join(s.data, "daemon.json")
	var pid *uint32
	var refusal error
	for {
		owned, err := s.storeIsOwned()
		if err != nil {
			return err
		}
		if !owned {
			return nil
		}
		if _, err := os.Stat(metadata); err == nil {
			// Shutdown removes the metadata early, so the pid must be read
			// before the stop request that may succeed.
			if pid == nil {
				if read, ok := s.daemonPID(metadata); ok {
					pid = &read
				}
			}
			if err := s.requestStop(); err != nil {
				// A daemon publishes its metadata before it listens, so a
				// stop this early has nothing to connect to yet.
				refusal = err
			} else {
				// Metadata is removed early in shutdown, so the file is no
				// evidence either way. Waiting covers an idle shutdown that
				// won the race with the request too.
				exited, err := s.waitForExit(deadline, pid)
				if err != nil {
					return err
				}
				if exited {
					return nil
				}
			}
		}
		if !time.Now().Before(deadline) {
			return s.terminateOwner(pid, refusal)
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// daemonPID is the pid recorded in the daemon metadata, when it is readable.
// A file being written, or removed by a shutdown in progress, simply has no
// pid to offer yet.
func (s *daemonStorage) daemonPID(metadata string) (uint32, bool) {
	body, err := core.ReadSharedFile(metadata)
	if err != nil {
		return 0, false
	}
	var document struct {
		Pid *uint64 `json:"pid"`
	}
	if err := json.Unmarshal(body, &document); err != nil || document.Pid == nil || *document.Pid > 0xffffffff {
		return 0, false
	}
	return uint32(*document.Pid), true
}

// terminateOwner stops a daemon that never answered a request. Deleting the
// files under a live writer is never correct, so the process goes first. The
// daemon runs in its own process group, so signalling that group cannot reach
// this test process.
func (s *daemonStorage) terminateOwner(pid *uint32, refusal error) error {
	if pid == nil {
		detail := ""
		if refusal != nil {
			detail = fmt.Sprintf(": %v", refusal)
		}
		return fmt.Errorf("fixture controller owns its store without publishing a usable pid%s", detail)
	}
	for _, signal := range []syscall.Signal{syscall.SIGTERM, syscall.SIGKILL} {
		core.TerminateProcessGroup(int(*pid), signal)
		exited, err := s.waitForExit(time.Now().Add(5*time.Second), pid)
		if err != nil {
			return err
		}
		if exited {
			return nil
		}
	}
	return fmt.Errorf("fixture daemon %d outlived SIGKILL or kept its store", *pid)
}

// storeIsOwned is whether a process still holds the store's sole-writer lock.
func (s *daemonStorage) storeIsOwned() (bool, error) {
	lock, err := os.OpenFile(filepath.Join(s.data, "controller.lock"), os.O_RDWR, 0)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("open fixture controller ownership lock: %w", err)
	}
	locked, err := core.TryLockFile(lock, false)
	if err != nil {
		_ = lock.Close()
		return false, err
	}
	if !locked {
		_ = lock.Close()
		return true, nil
	}
	if err := core.NewFileLock(lock).Release(); err != nil {
		_ = lock.Close()
		return false, fmt.Errorf("release fixture controller ownership probe: %w", err)
	}
	_ = lock.Close()
	return false, nil
}

func (s *daemonStorage) requestStop() error {
	command := ownTestDaemons(mjCommand(s.t, "daemon", "stop"))
	setEnv(command, "MJ_CONFIG_DIR", s.config)
	setEnv(command, "MJ_DATA_DIR", s.data)
	output, err := core.RunWithInput(command, nil)
	if err != nil {
		return err
	}
	if !output.Status.Success() {
		return fmt.Errorf("fixture daemon stop failed: %s: %s", output.Status, strings.TrimSpace(string(output.Stderr)))
	}
	return nil
}

// waitForExit is whether the store became free and its owner left before
// deadline.
//
// A daemon releases the store before it finishes writing its log, so the
// released lock alone is not enough: anything the departing process writes
// after the storage is removed recreates the directory tree underneath it.
func (s *daemonStorage) waitForExit(deadline time.Time, pid *uint32) (bool, error) {
	released, err := s.waitForRelease(deadline)
	if err != nil || !released {
		return false, err
	}
	if pid == nil {
		return true, nil
	}
	for processExists(*pid) {
		if !time.Now().Before(deadline) {
			return false, nil
		}
		time.Sleep(20 * time.Millisecond)
	}
	return true, nil
}

// waitForRelease is whether the store's owner released it before deadline.
func (s *daemonStorage) waitForRelease(deadline time.Time) (bool, error) {
	for {
		owned, err := s.storeIsOwned()
		if err != nil {
			return false, err
		}
		if !owned {
			return true, nil
		}
		if !time.Now().Before(deadline) {
			return false, nil
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// close tears the storage down once: it stops the daemon that owns it, shows
// the fixture's logs when the test failed, and removes the directory. A
// daemon that cannot be stopped keeps the directory and fails the test.
func (s *daemonStorage) close() {
	if s.closed {
		return
	}
	s.closed = true
	stopped := true
	if err := s.stopWriter(); err != nil {
		stopped = false
		s.t.Errorf("Could not stop fixture daemon: clean up fixture %s: %v; retained %s", s.root, err, s.root)
	}
	if stopped {
		if err := s.stopLocalWorkers(); err != nil {
			s.t.Errorf("Could not stop a fixture worker: clean up fixture %s: %v", s.root, err)
			s.retainRoot(fmt.Sprintf("a worker could not be stopped: %v", err))
		}
	}
	if stopped && s.afterStop != nil {
		if err := s.afterStop(); err != nil {
			s.t.Errorf("fixture cleanup after the daemon stopped: %v", err)
			s.retainRoot(fmt.Sprintf("cleanup after the daemon stopped failed: %v", err))
		}
	}
	if s.t.Failed() {
		entries, err := os.ReadDir(filepath.Join(s.data, "logs"))
		if err != nil {
			s.t.Logf("read fixture logs: %v", err)
		}
		for _, entry := range entries {
			tail, err := fileTail(filepath.Join(s.data, "logs", entry.Name()), 8192)
			if err != nil {
				s.t.Logf("read fixture log: %v", err)
				continue
			}
			s.t.Logf("fixture log tail: %s", tail)
		}
		// A daemon that panics or dies on a fatal runtime error says so only
		// on its standard error, which the launcher appends to this file. The
		// tail is long enough for the goroutine that failed.
		if tail, err := fileTail(core.DataLayoutAt(s.data).DaemonLog(), 65536); err == nil && len(tail) > 0 {
			s.t.Logf("fixture daemon output tail: %s", tail)
		}
	}
	if stopped && s.retain != "" {
		s.t.Logf("retained fixture %s: %s", s.root, s.retain)
	}
	if stopped && s.retain == "" {
		_ = os.RemoveAll(s.root)
	}
}

// stopLocalWorkers stops the workers of this store's local sessions. A
// worker outlives its daemon by design, so stopping the daemon leaves them
// running, and removing a worker's root only makes it fail on its next write.
// The daemon has stopped, so no new worker can start.
func (s *daemonStorage) stopLocalWorkers() error {
	workers := core.DataLayoutAt(s.data).WorkersDir()
	entries, err := os.ReadDir(workers)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	var failures []error
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		root := filepath.Join(workers, entry.Name())
		// Only a root where a worker took its lock can have a worker.
		if _, err := os.Stat(filepath.Join(root, "worker.lock")); errors.Is(err, fs.ErrNotExist) {
			continue
		} else if err != nil {
			failures = append(failures, err)
			continue
		}
		output, err := core.RunWithInput(newCommand(workerExecutable(s.t), "worker", "stop", "--root", root), nil)
		if err == nil && !output.Status.Success() {
			err = fmt.Errorf("%s: %s", output.Status, strings.TrimSpace(string(output.Stderr)))
		}
		if err != nil {
			failures = append(failures, fmt.Errorf("stop the worker in %s: %w", root, err))
		}
	}
	return errors.Join(failures...)
}

// fileTail is the last limit bytes of the file at path.
func fileTail(path string, limit int64) ([]byte, error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return nil, err
	}
	if _, err := file.Seek(max(info.Size()-limit, 0), io.SeekStart); err != nil {
		return nil, err
	}
	return io.ReadAll(io.LimitReader(file, limit))
}

// processExists is whether a process is still running. A zombie has exited
// and cannot hold or write the fixture store, even when the process table
// retains it because PID 1 does not reap.
func processExists(pid uint32) bool {
	if runtime.GOOS == "linux" {
		stat, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
		if err != nil {
			return false
		}
		// The state follows the parenthesised command name, which may itself
		// contain parentheses.
		text := string(stat)
		end := strings.LastIndexByte(text, ')')
		if end < 0 || end+2 >= len(text) {
			return false
		}
		return text[end+2] != 'Z'
	}
	return processExistsOnOtherPlatform(pid)
}

// readDaemonMetadata reads the daemon metadata file at path.
func readDaemonMetadata(t testing.TB, path string) client.DaemonMetadata {
	t.Helper()
	body, err := core.ReadSharedFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var metadata client.DaemonMetadata
	if err := json.Unmarshal(body, &metadata); err != nil {
		t.Fatal(err)
	}
	return metadata
}
