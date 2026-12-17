package pglocal

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"time"

	"golang.org/x/sys/windows"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// serverUser is this process's own user: pg_ctl itself gives up an
// administrator's rights before it starts the server.
type serverUser struct{}

func findServerUser(string) (serverUser, error) { return serverUser{}, nil }

func (serverUser) apply(*exec.Cmd) error { return nil }

func (serverUser) started() {}

func (serverUser) giveAll(string) error { return nil }

func (serverUser) makeDirectory(path string) error { return core.CreateOwnerOnlyDirectory(path) }

func (serverUser) writeFile(path, contents string) error {
	return os.WriteFile(path, []byte(contents), 0o600)
}

func (*Server) socketDirectory() (string, error) {
	return "", errors.New("the private PostgreSQL server listens on the loopback address on Windows")
}

// launch starts the server and waits until it answers or has ended. The
// shared helpers end everything a command leaves running, so pg_ctl starts
// detached here and this process watches for the server itself.
func (s *Server) launch(ctx context.Context, log string) error {
	command, err := s.command("pg_ctl", "start", "--no-wait", "--silent", "--pgdata="+s.cluster(), "--log="+log)
	if err != nil {
		return err
	}
	output := filepath.Join(s.directory, "start.log")
	if err := os.WriteFile(output, nil, 0o600); err != nil {
		return err
	}
	if _, err := core.SpawnDetached(command, output); err != nil {
		return err
	}
	// A server that failed before it could record its process shows only in
	// the log.
	background := context.WithoutCancel(ctx)
	for launched, seen := time.Now(), false; ; time.Sleep(50 * time.Millisecond) {
		running := s.runs(background)
		seen = seen || running
		switch {
		case running && ctx.Err() != nil:
			return errors.Join(ctx.Err(), s.stop(true))
		case running && s.answers(background):
			return nil
		case !running && (seen || time.Since(launched) > launchGrace):
			return errors.Join(ctx.Err(), fmt.Errorf("the server ended; see %s", output))
		}
	}
}

// launchGrace is how long Windows may take from starting pg_ctl to the
// server's first file. A virus scanner reads the programs first; pg_ctl's own
// default wait for a start is as long.
const launchGrace = 60 * time.Second

// processExists reports whether some process has the number.
func processExists(pid int) bool {
	handle, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, uint32(pid))
	if err != nil {
		return !errors.Is(err, windows.ERROR_INVALID_PARAMETER)
	}
	defer windows.CloseHandle(handle) //nolint:errcheck // nothing to do about it
	// A handle that somebody keeps lets a process that has ended be opened.
	var code uint32
	const stillActive = 259
	return windows.GetExitCodeProcess(handle, &code) != nil || code == stillActive
}

// freeSpace is how many bytes this user can still write in directory.
func freeSpace(directory string) (uint64, error) {
	path, err := windows.UTF16PtrFromString(directory)
	if err != nil {
		return 0, err
	}
	var free uint64
	if err := windows.GetDiskFreeSpaceEx(path, &free, nil, nil); err != nil {
		return 0, fmt.Errorf("ask how much space is free in %s: %w", directory, err)
	}
	return free, nil
}
