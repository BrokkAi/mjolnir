//go:build windows

package core

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"syscall"
	"testing"
)

const printArgumentsVariable = "MJ_TEST_PRINT_ARGUMENTS"

// The copied test binary stands in for hel.exe. It answers here, before the
// test flags are parsed, because some lines under test pass no arguments.
func init() {
	if os.Getenv(printArgumentsVariable) != "1" {
		return
	}
	if err := json.NewEncoder(os.Stdout).Encode(os.Args); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	os.Exit(0)
}

// runWindowsLine runs a remote line as OpenSSH for Windows does, which puts
// the whole line in quotes after `/c`.
// Each of environment overrides a variable.
func runWindowsLine(line string, environment ...string) ([]byte, error) {
	command := exec.Command("cmd.exe")
	command.SysProcAttr = &syscall.SysProcAttr{CmdLine: `cmd.exe /d /c "` + line + `"`}
	command.Env = append(append(os.Environ(), printArgumentsVariable+"=1", "TEMP=EXPANDED"), environment...)
	return command.CombinedOutput()
}

// percentDirectory is a directory whose name cmd.exe would expand, holding
// a copy of this test binary as hel.exe.
func percentDirectory(t *testing.T) string {
	t.Helper()
	directory := filepath.Join(t.TempDir(), "100% complete", "%TEMP%")
	if err := os.MkdirAll(directory, 0o700); err != nil {
		t.Fatal(err)
	}
	source, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	body, err := os.ReadFile(source)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(directory, "hel.exe"), body, 0o700); err != nil {
		t.Fatal(err)
	}
	return directory
}

// Hard-won: #2053: every command naming a path with `%` was refused.
func TestCmdKeepsAPercentInEveryArgument(t *testing.T) {
	program := filepath.Join(percentDirectory(t), "hel.exe")
	ssh := windowsHostTarget()
	// The program alone is its own case: `cmd.exe /c` treats a line that both
	// starts and ends with a quote specially.
	rows := [][]string{{program}, append([]string{program}, windowsPercentArguments...)}
	for _, argument := range windowsPercentArguments {
		rows = append(rows, []string{program, argument})
	}
	for _, args := range rows {
		for _, command := range []CommandSpec{
			SSHWindowsDirectCommand(SshTrafficClassControl, &ssh, args),
			SSHWindowsDirectCommandInHome(SshTrafficClassControl, &ssh, args),
		} {
			line := command.Args[len(command.Args)-1]
			marked, err := command.windowsLineWithStartMarker(line)
			if err != nil {
				t.Fatal(err)
			}
			for _, line := range []string{line, marked} {
				output, err := runWindowsLine(line)
				text := string(output)
				if line == marked {
					text = strings.TrimPrefix(text, strings.TrimSpace(SSHStartMarker)+"\r\n")
				}
				var got []string
				if err != nil || json.Unmarshal([]byte(text), &got) != nil || len(got) == 0 {
					t.Errorf("%s\n%v: %s", line, err, output)
					continue
				}
				if filepath.Clean(got[0]) != program || !reflect.DeepEqual(got[1:], args[1:]) {
					t.Errorf("%s\n got %q\nwant %q", line, got, args)
				}
			}
		}
	}
}

func TestWindowsWhereAndTarTakeAPercentDirectory(t *testing.T) {
	directory := percentDirectory(t)
	if err := os.WriteFile(filepath.Join(directory, "note.txt"), []byte("found it"), 0o600); err != nil {
		t.Fatal(err)
	}
	ssh := windowsHostTarget()
	run := func(command CommandSpec, environment ...string) ([]byte, error) {
		return runWindowsLine(command.Args[len(command.Args)-1], environment...)
	}
	where := func(name string) CommandSpec {
		return SSHWindowsDirectCommandInHomeReportingEntry(SshTrafficClassControl, &ssh, []string{"where.exe", "/Q", directory + ":" + name})
	}
	// Status 1 is "not found" only with the line printed after the `cd`; a
	// failed `cd` exits 1 without it (#2947).
	status := func(err error) int {
		var exit *exec.ExitError
		if errors.As(err, &exit) {
			return exit.ExitCode()
		}
		return 0
	}
	entered := WindowsHomeEntered + "\r\n"
	if output, err := run(where("hel.exe")); err != nil || string(output) != entered {
		t.Errorf("where.exe did not find hel.exe: %v: %q", err, output)
	}
	if output, err := run(where("absent.exe")); status(err) != 1 || string(output) != entered {
		t.Errorf("where.exe found a file that is not there: %v: %q", err, output)
	}
	missing := "USERPROFILE=" + filepath.Join(directory, "missing")
	if output, err := run(where("hel.exe"), missing); status(err) != 1 || strings.Contains(string(output), WindowsHomeEntered) {
		t.Errorf("a failed cd: %v: %q", err, output)
	}
	tar := SSHWindowsSystemTarCommandInHome(SshTrafficClassBulk, &ssh, []string{"-cf", "-", "-C", directory, "note.txt"})
	if output, err := run(tar); err != nil || !strings.Contains(string(output), "found it") {
		t.Errorf("tar.exe: %v: %.200q", err, output)
	}
}
