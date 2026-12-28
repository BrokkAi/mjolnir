//go:build windows

package workerstaging

import (
	"bytes"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

func TestWindowsStoreRunnerNativeHelper(t *testing.T) {
	switch os.Getenv("MJ_TEST_STORE_RUNNER") {
	case "exit1":
		fmt.Fprintln(os.Stderr, "hel-run-start")
		fmt.Fprintln(os.Stderr, "\nhel-run-exit: 1")
		os.Exit(1)
	case "killed":
		fmt.Fprintln(os.Stderr, "hel-run-start")
		os.Exit(9)
	case "missing-input":
		fmt.Fprint(os.Stdout, "hel-run-missing\r\n")
		os.Exit(1)
	case "stream-input":
		fmt.Fprintln(os.Stderr, "hel-run-start")
		if _, err := os.Stdout.Write(bytes.Repeat([]byte("x"), 128*1024)); err != nil {
			os.Exit(2)
		}
		hash := sha256.New()
		if _, err := io.Copy(hash, os.Stdin); err != nil {
			os.Exit(2)
		}
		if _, err := fmt.Fprintf(os.Stdout, "%x", hash.Sum(nil)); err != nil {
			os.Exit(2)
		}
		fmt.Fprintln(os.Stderr, "\nhel-run-exit: 0")
		os.Exit(0)
	}
}

func TestWindowsStoreRunnerNativeInputRetryAndConcurrentOutput(t *testing.T) {
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	payload := bytes.Repeat([]byte("input with spaces and % literal\n"), 8192)
	calls, ensures := 0, 0
	temp := t.TempDir()
	source := filepath.Join(temp, "worker.exe")
	if err := os.WriteFile(source, StampedWorker([]byte("worker")), 0o600); err != nil {
		t.Fatal(err)
	}
	inputPath := filepath.Join(temp, "seed.tar")
	if err := os.WriteFile(inputPath, payload, 0o600); err != nil {
		t.Fatal(err)
	}
	var files []*os.File
	executor := &workerTestExecutor{}
	executor.execute = func(command *core.CommandSpec) (core.CommandOutput, error) {
		if !strings.Contains(strings.Join(command.Args, " "), "windows-store") {
			t.Fatalf("unexpected ensure command: %+v", command)
		}
		ensures++
		return core.CommandOutput{Stderr: []byte("hel-run-start\n\nhel-run-exit: 0\n")}, nil
	}
	executor.executeWithStdin = func(_ *core.CommandSpec, input io.Reader) (core.CommandOutput, error) {
		calls++
		file, ok := input.(*os.File)
		if !ok {
			t.Fatalf("input is not a local file: %T", input)
		}
		if position, err := file.Seek(0, io.SeekCurrent); err != nil || position != 0 {
			t.Fatalf("input attempt %d did not start at zero: %d %v", calls, position, err)
		}
		files = append(files, file)
		mode := "stream-input"
		if calls == 1 {
			mode = "missing-input"
		}
		command := core.CommandSpec{Program: executable, Args: []string{"-test.run=^TestWindowsStoreRunnerNativeHelper$"}, Env: map[string]string{"MJ_TEST_STORE_RUNNER": mode}}
		return (core.ProcessExecutor{}).ExecuteWithStdin(&command, input)
	}
	locator := &core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorSshBare, SSH: &core.SshTarget{Destination: "test", Os: core.SshHostOsWindows}}
	runner := &WindowsStoreRunner{executor: executor, locator: locator, executable: "missing.exe", source: source}
	output, err := runner.RunWithInput([]string{"seed"}, inputPath)
	expected := sha256.Sum256(payload)
	if err != nil || output.Status != 0 || calls != 2 || ensures != 1 || len(files) != 2 || files[0] == files[1] {
		t.Fatalf("status=%d calls=%d ensures=%d files=%d err=%v", output.Status, calls, ensures, len(files), err)
	}
	for _, file := range files {
		if err := file.Close(); !errors.Is(err, os.ErrClosed) {
			t.Fatalf("input file is still open: %v", err)
		}
	}
	want := append(bytes.Repeat([]byte("x"), 128*1024), []byte(fmt.Sprintf("%x", expected))...)
	if !bytes.Equal(output.Stdout, want) || len(output.Stderr) != 0 {
		t.Fatalf("stdout length=%d stderr=%q", len(output.Stdout), output.Stderr)
	}
	calls = 0
	runner.readOnly = true
	executor.executeWithStdin = func(_ *core.CommandSpec, input io.Reader) (core.CommandOutput, error) {
		calls++
		command := core.CommandSpec{Program: executable, Args: []string{"-test.run=^TestWindowsStoreRunnerNativeHelper$"}, Env: map[string]string{"MJ_TEST_STORE_RUNNER": "exit1"}}
		return (core.ProcessExecutor{}).ExecuteWithStdin(&command, input)
	}
	output, err = runner.RunWithInput([]string{"seed"}, inputPath)
	if err != nil || output.Status != 1 || calls != 1 {
		t.Fatalf("immediate exit: status=%d calls=%d err=%v", output.Status, calls, err)
	}
}

func nativeStoreCommand(command core.CommandSpec, profile string) *exec.Cmd {
	line := command.Args[len(command.Args)-1]
	c := exec.Command("cmd.exe")
	c.SysProcAttr = &syscall.SysProcAttr{CmdLine: `cmd.exe /d /c "` + line + `"`}
	c.Env = append(os.Environ(), "USERPROFILE="+profile)
	return c
}

func TestWindowsStoreRunnerNativeMissingExecutable(t *testing.T) {
	command := core.SSHWindowsDirectCommandInHomeReportingMissing(core.SshTrafficClassControl,
		windowsTestLocator().SSH, []string{`worker store\missing worker.exe`})
	out, err := core.RunWithInput(nativeStoreCommand(command, t.TempDir()), nil)
	if err != nil {
		t.Fatal(err)
	}
	if out.Status.ExitCode() != 1 || string(out.Stdout) != "hel-run-missing\r\n" || len(out.Stderr) != 0 {
		t.Fatalf("status=%d stdout=%q stderr=%q", out.Status.ExitCode(), out.Stdout, out.Stderr)
	}
}

func TestWindowsStoreRunnerNativeDigest(t *testing.T) {
	const entry = `worker store\worker build.exe`
	for _, tc := range []struct {
		name   string
		data   []byte
		marker string
	}{
		{"missing", nil, "hel-run-missing\r\n"},
		{"empty", []byte{}, "hel-run-empty\r\n"},
		{"nonempty", []byte("worker\x00\xff\r\n"), ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			profile := filepath.Join(t.TempDir(), "test profile")
			path := filepath.Join(profile, entry)
			if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
				t.Fatal(err)
			}
			if tc.data != nil {
				if err := os.WriteFile(path, tc.data, 0o600); err != nil {
					t.Fatal(err)
				}
			}
			command := core.SSHWindowsStoreDigestCommand(windowsTestLocator().SSH, entry)
			out, err := core.RunWithInput(nativeStoreCommand(command, profile), nil)
			if err != nil {
				t.Fatal(err)
			}
			if out.Status.ExitCode() != 0 || len(out.Stderr) != 0 {
				t.Fatalf("status=%d stdout=%q stderr=%q", out.Status.ExitCode(), out.Stdout, out.Stderr)
			}
			if tc.marker != "" {
				if string(out.Stdout) != tc.marker {
					t.Fatalf("stdout=%q, want %q", out.Stdout, tc.marker)
				}
				return
			}
			want := fmt.Sprintf("%x", sha256.Sum256(tc.data))
			for _, line := range strings.Split(string(out.Stdout), "\n") {
				if strings.EqualFold(strings.Join(strings.Fields(line), ""), want) {
					return
				}
			}
			t.Fatalf("missing SHA256 %s in certutil output %q", want, out.Stdout)
		})
	}
}

func TestWindowsStoreRunnerNativeStartAndRetry(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, mode             string
		firstMissing, failCD   bool
		wantCalls, wantEnsures int
		wantErr                string
	}{
		{"missing build", "exit1", true, false, 2, 1, ""},
		{"failed cd", "exit1", false, true, 1, 0, "outcome unknown"},
		{"git status one", "exit1", false, false, 1, 0, ""},
		{"killed after start", "killed", false, false, 1, 0, "did not report completion"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls, ensures := 0, 0
			run := func() (core.CommandOutput, error) {
				calls++
				program := exe
				if tc.firstMissing && calls == 1 {
					program = filepath.Join(t.TempDir(), "missing worker.exe")
				}
				locator := windowsTestLocator()
				command := core.SSHWindowsDirectCommandInHomeReportingMissing(core.SshTrafficClassControl, locator.SSH,
					[]string{program, "-test.run=^TestWindowsStoreRunnerNativeHelper$"})
				profile := t.TempDir()
				if tc.failCD {
					profile = filepath.Join(profile, "missing")
				}
				c := nativeStoreCommand(command, profile)
				c.Env = append(c.Env, "MJ_TEST_STORE_RUNNER="+tc.mode)
				out, err := core.RunWithInput(c, nil)
				if err != nil {
					return core.CommandOutput{}, err
				}
				return core.CommandOutput{Status: out.Status.ExitCode(), Stdout: out.Stdout, Stderr: out.Stderr}, nil
			}
			_, err := runWindowsStoreOperation(false, run, func() error { ensures++; return nil })
			if calls != tc.wantCalls || ensures != tc.wantEnsures || (tc.wantErr == "" && err != nil) || (tc.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tc.wantErr))) {
				t.Fatalf("calls=%d ensures=%d err=%v", calls, ensures, err)
			}
		})
	}
}

// This native test takes a separately built worker so it exercises the real
// dispatch framing around a child that writes to inherited stderr.
func TestWindowsStoreRunnerNativeGitStderrFraming(t *testing.T) {
	worker := os.Getenv("MJ_TEST_WINDOWS_WORKER")
	if worker == "" {
		t.Skip("set MJ_TEST_WINDOWS_WORKER to a built worker")
	}
	for _, want := range []string{"diagnostic", "diagnostic\n"} {
		t.Run(fmt.Sprintf("newline=%t", strings.HasSuffix(want, "\n")), func(t *testing.T) {
			alias := "!printf diagnostic >&2; exit 3"
			if strings.HasSuffix(want, "\n") {
				alias = `!printf 'diagnostic\n' >&2; exit 3`
			}
			request, err := core.EncodeWindowsGitRequest(core.WindowsGitRequest{Args: []string{"-c", "alias.test-exit=" + alias, "test-exit"}, Env: map[string]string{"GIT_CONFIG_NOSYSTEM": "1", "GIT_CONFIG_GLOBAL": os.DevNull}})
			if err != nil {
				t.Fatal(err)
			}
			out, err := runWindowsStoreOperation(false, func() (core.CommandOutput, error) {
				result, err := core.RunWithInput(exec.Command(worker, "worker", "--hel-run", "windows-git", "--request", request), nil)
				if err != nil {
					return core.CommandOutput{}, err
				}
				return core.CommandOutput{Status: result.Status.ExitCode(), Stdout: result.Stdout, Stderr: result.Stderr}, nil
			}, func() error { t.Fatal("unexpected retry"); return nil })
			if err != nil || out.Status != 3 || string(out.Stderr) != want {
				t.Fatalf("status=%d stderr=%q err=%v", out.Status, out.Stderr, err)
			}
		})
	}
}
