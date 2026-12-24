// Port of the PTY test in mj-harness-install/src/login_environment.rs (Unix
// only).

//go:build unix

package harnessinstall

import (
	"bytes"
	"context"
	"errors"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/charmbracelet/x/xpty"
	"golang.org/x/sys/unix"
)

// Hard-won: #1684: a session-triggered daemon replacement stopped its login shell on SIGTTIN.
func TestLoginCaptureRestoresTheCallersTerminalAfterSuccessAndFailure(t *testing.T) {
	const child = "MJ_TEST_LOGIN_CAPTURE_TERMINAL"
	if os.Getenv(child) != "" {
		loginCaptureTerminalChild(t)
		return
	}

	pty, err := xpty.NewUnixPty(80, 24)
	if err != nil {
		t.Fatal(err)
	}
	defer pty.Close()
	command := exec.Command(os.Args[0], "-test.run", "^TestLoginCaptureRestoresTheCallersTerminalAfterSuccessAndFailure$", "-test.v")
	command.Env = append(os.Environ(), child+"=1")
	// Keep the PTY off stdio: the real probe captures its output in pipes.
	// The child holds the slave as descriptor 3 and makes it its
	// controlling terminal in a session of its own.
	command.ExtraFiles = []*os.File{pty.Slave()}
	command.SysProcAttr = &syscall.SysProcAttr{Setsid: true, Setctty: true, Ctty: 3}
	var stdout, stderr bytes.Buffer
	command.Stdin = bytes.NewReader(nil)
	command.Stdout, command.Stderr = &stdout, &stderr
	if err := command.Run(); err != nil {
		t.Fatalf("%v\n%s\n%s", err, stdout.String(), stderr.String())
	}
}

func loginCaptureTerminalChild(t *testing.T) {
	terminal, err := os.Open("/dev/tty")
	if err != nil {
		t.Fatal(err)
	}
	defer terminal.Close()
	assertForeground := func() {
		t.Helper()
		foreground, err := unix.IoctlGetInt(int(terminal.Fd()), unix.TIOCGPGRP)
		if err != nil {
			t.Fatal(err)
		}
		if foreground != unix.Getpgrp() {
			t.Fatalf("foreground group %d, this process's group %d", foreground, unix.Getpgrp())
		}
	}
	assertForeground()
	home := t.TempDir()
	// Bash also accepts the C-shell invocation (login argv[0], script on
	// stdin). Exercise both executor paths without requiring tcsh.
	stdinShell := filepath.Join(home, "tcsh")
	if err := os.Symlink("/bin/bash", stdinShell); err != nil {
		t.Fatal(err)
	}
	writeProfile := func(text string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(home, ".bash_profile"), []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	for _, shell := range []string{"/bin/bash", stdinShell} {
		for _, cancellable := range []bool{false, true} {
			account := Account{user: "fixture-user", home: home, shell: shell}
			var cancellation context.Context
			cancel := context.CancelFunc(func() {})
			if cancellable {
				cancellation, cancel = context.WithCancel(context.Background())
			}
			writeProfile("export LARGE='" + strings.Repeat("x", 80_000) + "'\n")
			environment, err := discoverAccount(account, 5*time.Second, cancellation)
			if err != nil {
				t.Fatal(err)
			}
			if len(environment["LARGE"]) != 80_000 {
				t.Fatalf("LARGE has %d bytes", len(environment["LARGE"]))
			}
			assertForeground()

			writeProfile("exit 42\n")
			_, err = discoverAccount(account, 5*time.Second, cancellation)
			if err == nil || !strings.Contains(err.Error(), "42") {
				t.Fatalf("%v", err)
			}
			assertForeground()

			if cancellable {
				ready := filepath.Join(home, "ready")
				writeProfile("echo $$ > \"$HOME/ready\"; sleep 60\n")
				started := time.Now()
				type readied struct {
					pid int
					err error
				}
				cancelled := make(chan readied, 1)
				go func() {
					for {
						if body, err := os.ReadFile(ready); err == nil && strings.HasSuffix(string(body), "\n") {
							if pid, err := strconv.Atoi(strings.TrimSpace(string(body))); err == nil {
								cancel()
								cancelled <- readied{pid: pid}
								return
							}
						}
						if time.Since(started) >= 5*time.Second {
							cancel()
							cancelled <- readied{err: errors.New("the login shell never became ready")}
							return
						}
						time.Sleep(5 * time.Millisecond)
					}
				}()
				_, err := discoverAccount(account, 5*time.Second, cancellation)
				result := <-cancelled
				if result.err != nil {
					t.Fatal(result.err)
				}
				if !errors.Is(err, core.ErrOperationCancelled) {
					t.Fatalf("%v", err)
				}
				assertForeground()
				if err := unix.Kill(result.pid, 0); !errors.Is(err, unix.ESRCH) {
					t.Fatalf("the cancelled shell %d: %v", result.pid, err)
				}
				if err := os.Remove(ready); err != nil {
					t.Fatal(err)
				}
			}
			cancel()
		}
	}
}

// #2321: the login shell's PATH replaced the image's, so tools an image put on PATH did not run.
func TestImageOverlayAppendsOnlyTheImagePathEntriesTheLoginShellLacks(t *testing.T) {
	text := func(value string) *string { return &value }
	for _, test := range []struct {
		name string
		// login and image are nil when that side has no PATH.
		login, image, want *string
	}{
		{"image order after the login shell's", text("/login/bin:/usr/bin"), text("/image/b:/usr/bin:/image/a"),
			text("/login/bin:/usr/bin:/image/b:/image/a")},
		{"other spellings of one directory", text("/login/bin/:/usr/bin"), text("/login/bin:/usr//bin:/image:/image/:/image/."),
			text("/login/bin/:/usr/bin:/image")},
		// Each of these would otherwise name a place in the checkout.
		{"entries relative to a working directory", text("/usr/bin"), text(":/image::.:./bin:bin:../bin:~/bin:"), text("/usr/bin:/image")},
		{"nothing usable in the image", text("/usr/bin"), text(":.:"), text("/usr/bin")},
		{"empty image", text("/usr/bin"), text(""), text("/usr/bin")},
		{"no image", text("/usr/bin"), nil, text("/usr/bin")},
		{"the login shell's own spelling", text(":/usr/bin:/usr/bin:.:"), text("/image"), text(":/usr/bin:/usr/bin:.::/image")},
		{"empty login", text(""), text(":/image"), text("/image")},
		{"no login", nil, text(".:/image"), text("/image")},
		{"no login and nothing usable in the image", nil, text("."), nil},
	} {
		t.Run(test.name, func(t *testing.T) {
			discovered := LoginEnvironmentEnvironment{}
			if test.login != nil {
				discovered["PATH"] = *test.login
			}
			ambient := map[string]string{}
			if test.image != nil {
				ambient["PATH"] = *test.image
			}
			OverlayImageEnvironment(discovered, maps.All(ambient))
			got, ok := discovered["PATH"]
			if ok != (test.want != nil) || ok && got != *test.want {
				t.Fatalf("PATH %q (set: %t)", got, ok)
			}
		})
	}
}
