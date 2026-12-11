// Port of mj-cli/src/daemon/wait_exit.rs.
//
// Wait for one daemon process and record its abnormal exit
// (`mj daemon-wait-exit`).

package cli

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"syscall"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// daemonWaitExitArgs are the arguments of `mj daemon-wait-exit` (Rust
// `DaemonWaitExitArgs`, a clap Args struct): `--exit-dir <EXIT_DIR>`, the
// hidden `--launch-id`, `--clean-environment` and `--keep-env`, and the
// required trailing command, which may begin with hyphens
// (`trailing_var_arg`, `allow_hyphen_values`).
type daemonWaitExitArgs struct {
	exitDir string
	// launchID names the launch this waiter belongs to; nil for a legacy
	// direct waiter.
	launchID *string
	// cleanEnvironment starts the daemon with only the keepEnv names.
	cleanEnvironment bool
	keepEnv          []string
	command          []string
}

// waiterSignals (Unix) are ignored by the waiter and restored to their
// defaults in the daemon it starts.
var waiterSignals = []os.Signal{syscall.SIGINT, syscall.SIGTERM, syscall.SIGHUP}

// waiterLockHeld is the launch waiter lock, which the waiter keeps open
// until the process exits (Rust forgets the file). Go opens files
// non-inheritable, so exec leaves it out of the daemon and its children.
var waiterLockHeld *os.File //nolint:unused // holds the lock open until exit

// waitExitRun runs the daemon command, waits for it, and records an exit
// other than 0 or core.StoreOwnedExitCode in args.exitDir (Rust
// `wait_exit::run`).
func waitExitRun(args daemonWaitExitArgs) error {
	// Legacy direct waiters have no ID and retain their prior behavior.
	if args.launchID != nil {
		id := *args.launchID
		if !core.ValidLaunchID(id) {
			return errors.New("invalid daemon launch ID") //l10n:ignore the waiter is internal: what it reports goes to the daemon log
		}
		dataDir := filepath.Dir(args.exitDir)
		if dataDir == args.exitDir {
			return errors.New("daemon exit directory has no parent") //l10n:ignore the waiter is internal: what it reports goes to the daemon log
		}
		path := core.DataLayoutAt(dataDir).DaemonLaunchWaiterLock(id)
		file, err := os.OpenFile(path, os.O_RDWR, 0)
		if errors.Is(err, fs.ErrNotExist) {
			file = nil
		} else if err != nil {
			return fmt.Errorf("open daemon launch waiter lock: %w", err) //l10n:ignore the waiter is internal: what it reports goes to the daemon log
		}
		observation := core.WaiterStartMissing
		if file != nil {
			observation, err = waiterStartObservation(file, path)
			if err != nil {
				_ = file.Close()
				return err
			}
		}
		switch core.WaiterAtStart(observation) {
		case core.WaiterDecisionExit:
			if file != nil {
				_ = file.Close()
			}
			return nil
		case core.WaiterDecisionSpawn:
		default:
			panic("waiter has not spawned")
		}
		waiterLockHeld = file
		if _, err := fmt.Fprintf(file, "%d\n", os.Getpid()); err != nil {
			return fmt.Errorf("write daemon exit waiter pid: %w", err) //l10n:ignore the waiter is internal: what it reports goes to the daemon log
		}
	}

	if len(args.command) == 0 {
		return errors.New("missing daemon program") //l10n:ignore the waiter is internal: what it reports goes to the daemon log
	}
	program, childArgs := args.command[0], args.command[1:]
	arguments := append([]string(nil), childArgs...)
	if runtime.GOOS == "linux" {
		// systemd-run execs the live waiter's inode, which survives an
		// upgrade.
		executable := fmt.Sprintf("/proc/%d/exe", os.Getpid())
		for index, arg := range arguments {
			if program != "/proc/self/exe" && arg == "/proc/self/exe" {
				arguments[index] = executable
			}
		}
	}
	// Arguments are not inherited by the daemon's workers or other children.
	if args.launchID != nil {
		arguments = append(arguments, "--launch-id", *args.launchID)
	}
	command := exec.Command(program, arguments...)
	if args.cleanEnvironment {
		command.Env = []string{}
		for _, name := range args.keepEnv {
			if value, ok := os.LookupEnv(name); ok {
				command.Env = append(command.Env, name+"="+value)
			}
		}
	}
	if runtime.GOOS != "windows" {
		if (program == "/proc/self/exe" || isNamedMJ(program)) && len(childArgs) > 0 && childArgs[0] == "daemon-run" {
			command.Args[0] = "mj"
		}
		// SIG_IGN would survive exec into the daemon, and Go has no
		// pre_exec to restore the defaults there. Catching the signals here
		// ignores them in the waiter, and exec resets caught signals to
		// their defaults in the daemon, which installs its own shutdown
		// handlers.
		ignored := make(chan os.Signal, 1)
		signal.Notify(ignored, waiterSignals...)
		defer signal.Stop(ignored)
		go func() {
			for range ignored {
			}
		}()
	}
	configureWaiterChild(command)

	startedAt := time.Now().UTC()
	var dataDir *string
	if parent := filepath.Dir(args.exitDir); parent != args.exitDir {
		dataDir = &parent
	}
	var priorLogs map[string]struct{}
	if dataDir != nil {
		priorLogs = client.ExistingDaemonLogNames(*dataDir)
	}
	// Inherit stdio without creating any pipes. The waiter owns no daemon
	// state.
	command.Stdin, command.Stdout, command.Stderr = os.Stdin, os.Stdout, os.Stderr
	if err := command.Start(); err != nil {
		return fmt.Errorf("spawn daemon program %s: %w", core.RustDebugString(program), err) //l10n:ignore the waiter is internal: what it reports goes to the daemon log
	}
	childPID := uint32(command.Process.Pid)
	err := command.Wait()
	var exit *exec.ExitError
	if err != nil && !errors.As(err, &exit) {
		return fmt.Errorf("wait for daemon process: %w", err) //l10n:ignore the waiter is internal: what it reports goes to the daemon log
	}
	status := command.ProcessState
	code, hasCode := exitCode(status)
	var exitCodePointer *int32
	if hasCode {
		exitCodePointer = &code
	}
	switch core.WaiterAtExit(exitCodePointer) {
	case core.WaiterDecisionExit:
		return nil
	case core.WaiterDecisionRecordExit:
	default:
		panic("daemon has exited")
	}

	signalNumber, signalName, coreDumped := waiterExitSignal(status)
	waiterPID := uint32(os.Getpid())
	var logFile *string
	if dataDir != nil {
		logFile = launchLogFile(*dataDir, args.launchID, childPID, startedAt, priorLogs)
	}
	record := core.DaemonExitRecord{
		Schema:     core.DaemonExitSchema,
		Pid:        childPID,
		WaiterPid:  &waiterPID,
		LaunchID:   args.launchID,
		LogFile:    logFile,
		ExitedAt:   time.Now().UTC().Format("2006-01-02T15:04:05Z"),
		Signal:     signalNumber,
		SignalName: signalName,
		CoreDumped: coreDumped,
	}
	if hasCode {
		record.ExitCode = &code
	}
	if _, err := core.WriteDaemonExitRecord(args.exitDir, &record); err != nil {
		fmt.Fprintf(os.Stderr, "could not record exit of daemon %d: %s\n", childPID, err) //l10n:ignore the waiter is internal: what it reports goes to the daemon log
	}
	return nil
}

// waiterStartObservation locks the launch's waiter lock file and says what
// the waiter found: a file nobody has claimed, one that is claimed or
// locked, or one that is no longer at its path.
func waiterStartObservation(file *os.File, path string) (core.WaiterStart, error) {
	locked, err := core.TryLockFile(file, false)
	if err != nil {
		return 0, fmt.Errorf("lock daemon launch waiter: %w", err) //l10n:ignore the waiter is internal: what it reports goes to the daemon log
	}
	if !locked {
		return core.WaiterStartOccupied, nil
	}
	matches, err := lockFileMatchesPath(file, path)
	if err != nil {
		return 0, err
	}
	if !matches {
		return core.WaiterStartMissing, nil
	}
	info, err := file.Stat()
	if err != nil {
		return 0, fmt.Errorf("inspect daemon launch waiter file: %w", err) //l10n:ignore the waiter is internal: what it reports goes to the daemon log
	}
	if info.Size() == 0 {
		return core.WaiterStartAcquired, nil
	}
	return core.WaiterStartOccupied, nil
}

// launchLogFile is the name of the daemon log the launch wrote: the one its
// launch sidecar records, or else the newest log of childPID written since
// startedAt that did not exist before the launch.
func launchLogFile(dataDir string, launchID *string, childPID uint32, startedAt time.Time, priorLogs map[string]struct{}) *string {
	if bytes, err := os.ReadFile(core.DataLayoutAt(dataDir).DaemonLaunchSidecar()); err == nil {
		var launch core.DaemonLaunch
		if json.Unmarshal(bytes, &launch) == nil && launchID != nil && launch.LaunchID == *launchID && launch.LogFile != nil {
			if _, found := client.NamedDaemonLog(dataDir, *launch.LogFile); found {
				return launch.LogFile
			}
		}
	}
	path, found, err := client.DaemonLogPathSince(dataDir, childPID, &startedAt, priorLogs)
	if err != nil || !found {
		return nil
	}
	name := filepath.Base(path)
	return &name
}

// isNamedMJ is whether program's file name is `mj`.
func isNamedMJ(program string) bool {
	name, ok := pathFileName(program)
	return ok && name == "mj"
}

// exitCode is Rust's ExitStatus::code: none for a process ended by a
// signal.
func exitCode(status *os.ProcessState) (int32, bool) {
	code := status.ExitCode()
	if code < 0 {
		return 0, false
	}
	return int32(code), true
}
