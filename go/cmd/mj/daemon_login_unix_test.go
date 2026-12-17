//go:build unix

// Port of the Unix-only login terminal test of mj-cli/tests/daemon_startup.rs
// (its `#[cfg(unix)]` items prepare_upgrade, daemon_login_cleanup and
// daemon_login_terminal_writes_daemon_profile_and_disconnect_kills_harness_group),
// which need a Unix PTY.

package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// prepareUpgrade asks a daemon to prepare for replacement, as a client does.
// A daemon with its own work in flight answers `UpgradePending` and starts
// draining, so a client asks again until the daemon has closed admission.
// It fails, naming what the daemon was waiting for, when that does not
// happen.
func prepareUpgrade(ctx context.Context, t testing.TB, metadata client.DaemonMetadata) error {
	request := func(action client.DaemonAction) (client.DaemonReply, error) {
		daemon, err := client.DaemonClientConnect(ctx, metadata)
		if err != nil {
			return nil, err
		}
		defer daemon.Close()
		return daemon.Request(ctx, action)
	}
	deadline := time.Now().Add(20 * time.Second)
	for {
		reply, err := request(client.DaemonActionPrepareUpgrade{})
		if err != nil {
			return err
		}
		switch reply.(type) {
		case client.DaemonReplyDone:
			return nil
		case client.DaemonReplyUpgradePending:
			if time.Now().Before(deadline) {
				blockers, err := request(client.DaemonActionUpgradeBlockers{})
				if err != nil {
					return err
				}
				t.Logf("upgrade preparation is waiting for %+v", blockers)
				time.Sleep(50 * time.Millisecond)
				continue
			}
		default:
		}
		blockers, err := request(client.DaemonActionUpgradeBlockers{})
		if err != nil {
			return err
		}
		return fmt.Errorf("upgrade preparation was not admitted: %+v; the daemon reports %+v", reply, blockers)
	}
}

// Real daemon/control/PTY/harness boundary, including a disconnected login.
//
// Each ending is a subtest of its own, as each runs against a fresh store.
//
// Hard-won: 9952f0845: preparation helpers in their own groups survived a closed login pane
func TestDaemonLoginTerminalWritesDaemonProfileAndDisconnectKillsHarnessGroup(t *testing.T) {
	for ending := range 3 {
		t.Run(fmt.Sprintf("ending-%d", ending), func(t *testing.T) {
			daemonLoginCleanup(t, ending)
		})
	}
}

// loginChildAlive is whether the process pid is still running; on Linux a
// zombie is not.
func loginChildAlive(pid int) bool {
	if runtime.GOOS == "linux" {
		state, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
		if err != nil {
			return false
		}
		fields := strings.Fields(string(state))
		return len(fields) <= 2 || fields[2] != "Z"
	}
	return syscall.Kill(pid, 0) == nil
}

func daemonLoginCleanup(t *testing.T, ending int) {
	storage := upgradeStorage(t)
	user := filepath.Join(storage.path(), "user")
	tools := filepath.Join(storage.path(), "tools")
	home := filepath.Join(user, ".config/opencode")
	for _, path := range []string{home, tools} {
		if err := os.MkdirAll(path, 0o777); err != nil {
			t.Fatal(err)
		}
	}
	core.InstallFakeCommand(tools, "opencode", `
if [ "$1 $2" != 'auth login' ]; then exit 1; fi
login_home="$XDG_CONFIG_HOME/opencode"
if [ -e "$login_home/cancel" ]; then
  sleep 600 & child=$!
  printf '%s' "$child" > "$login_home/child"
  printf 'waiting'
  wait
else
  head -c 131072 /dev/zero | tr '\000' x
  printf '\nCode: '
  read -r code
  stty size > "$login_home/size"
  printf '%s' "${MJ_DATABASE_URL-}" > "$login_home/database"
  printf '%s' "$code" > "$login_home/credential"
  printf 'saved\n'
fi
`)
	path := tools + ":/usr/bin:/bin"
	config := core.DefaultConfig()
	config.Phone.Enabled = false
	profile := core.NewHarnessProfile(core.HarnessKindOpenCode, home)
	profile.Environment.Insert("PATH", path)
	config.Profiles["fixture"] = profile
	preparation, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = preparation.Close() })
	preparationPort := preparation.Addr().(*net.TCPAddr).Port
	afterCancel := filepath.Join(storage.path(), "written-after-cancel")
	helper := filepath.Join(storage.path(), "preparation.py")
	helperTrace := filepath.Join(storage.path(), "helper-trace.txt")
	if err := os.WriteFile(helper, []byte(strings.NewReplacer(
		"{port}", strconv.Itoa(preparationPort),
		"{output}", strconv.Quote(afterCancel),
		"{trace}", strconv.Quote(helperTrace),
	).Replace(`
import os, socket, subprocess
# Say who started this helper. The login's own Node probe is the login's to
# stop; the daemon probes Node too wherever it asks the Claude CLI for usage
# (macOS), and those are the daemon's.
parent = subprocess.run(['ps', '-o', 'pid=,ppid=,pgid=,command=', '-p', str(os.getppid())],
                        capture_output=True, text=True).stdout.strip()
owner = 'login' if ' login ' in parent + ' ' else 'other'
open({trace}, 'a').write('helper pid=%d pgid=%d owner=%s parent: %s\n' % (os.getpid(), os.getpgid(0), owner, parent))
s = socket.create_connection(('127.0.0.1', {port}))
s.sendall(('%d %s\n' % (os.getpid(), owner)).encode())
s.recv(1)
if owner == 'login':
    open({output}, 'w').write('helper survived cancellation')
`)), 0o666); err != nil {
		t.Fatal(err)
	}
	core.InstallFakeCommand(tools, "node", fmt.Sprintf("exec /usr/bin/python3 '%s'", helper))
	preparedProfile := core.NewHarnessProfile(core.HarnessKindClaude, filepath.Join(storage.path(), "claude"))
	preparedProfile.Environment.Insert("PATH", path)
	preparedProfile.Environment.Insert("HOME", user)
	preparedProfile.Environment.Insert("XDG_CACHE_HOME", filepath.Join(storage.path(), "cache"))
	config.Profiles["preparation"] = preparedProfile
	if err := config.SaveTo(filepath.Join(storage.path(), "config/config.toml")); err != nil {
		t.Fatal(err)
	}
	command := upgradeCommand(t, storage, "daemon-run")
	agentIsolationUnder(t, storage.path()).apply(command)
	setEnv(command, "HOME", user)
	setEnv(command, "XDG_CONFIG_HOME", filepath.Join(user, ".config"))
	setEnv(command, "XDG_DATA_HOME", filepath.Join(user, ".local/share"))
	setEnv(command, "PATH", path)
	command.Stdin = nil
	command.Stdout = nil
	daemonLog, err := os.Create(filepath.Join(storage.path(), "login-daemon.log"))
	if err != nil {
		t.Fatal(err)
	}
	command.Stderr = daemonLog
	daemon := spawn(t, command)
	_ = daemonLog.Close()
	deadline := time.Now().Add(30 * time.Second)
	progress := "opening the preparation login"
	note := func(text string) { progress = text }
	data := filepath.Join(storage.path(), "data")
	var metadata client.DaemonMetadata
	var endpoint *client.APIEndpointMetadata
	for endpoint == nil {
		if bytes, err := os.ReadFile(filepath.Join(data, "daemon.json")); err == nil {
			var published client.DaemonMetadata
			if err := json.Unmarshal(bytes, &published); err == nil {
				if address, err := client.ReadAPIEndpointFrom(client.APIEndpointPathIn(data)); err == nil && address != nil {
					metadata, endpoint = published, address
					break
				}
			}
		}
		if daemon.tryWait() != nil {
			t.Fatal("login test daemon exited")
		}
		if !time.Now().Before(deadline) {
			t.Fatal("login test daemon failed to publish metadata")
		}
		time.Sleep(10 * time.Millisecond)
	}

	// The whole exchange has thirty seconds.
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	bodyDeadline, _ := ctx.Deadline()
	failure := loginExchange(ctx, t, bodyDeadline, ending, daemon, preparation.(*net.TCPListener), metadata, endpoint,
		home, afterCancel, note)
	if failure != nil {
		if ctx.Err() == nil && time.Now().Before(bodyDeadline) {
			t.Fatal(failure)
		}
		// Say which helpers ran and what is still alive: a helper that
		// outlives its login is the failure this test exists to catch.
		// List all of the user's processes: one can change parent or group
		// before this report runs, so any selection rule can miss the one that
		// stalled. Names only: other programs' arguments can hold secrets.
		uid := strconv.Itoa(os.Geteuid())
		output, psErr := core.RunWithInput(exec.Command("ps", "-u", uid, "-o", "pid=,ppid=,pgid=,stat=,wchan=,comm="), nil)
		var processes, psProblem string
		if psErr != nil {
			psProblem = fmt.Sprintf("could not run ps: %v", psErr)
		} else {
			processes = string(output.Stdout)
			psProblem = strings.TrimSpace(string(output.Stderr))
		}
		trace, _ := os.ReadFile(helperTrace)
		t.Fatalf("daemon login integration timed out in ending %d while: %s (%v)\nhelpers started:\n%s\nprocesses owned by the test user (pid ppid pgid stat wchan name):\n%s\nps stderr: %s",
			ending, progress, failure, trace, processes, psProblem)
	}
	daemon.wait()
}

// loginExchange is what the Rust test runs inside its thirty-second timeout:
// the preparation helper's group dies with its login, then the daemon's
// login terminals write the daemon's profile and a disconnect kills the
// harness's group. A failed expectation is the error.
func loginExchange(
	ctx context.Context,
	t *testing.T,
	deadline time.Time,
	ending int,
	daemon *child,
	preparation *net.TCPListener,
	metadata client.DaemonMetadata,
	endpoint *client.APIEndpointMetadata,
	home, afterCancel string,
	note func(string),
) error {
	httpClient, err := client.NewHttpDaemonClient("http://"+endpoint.Address.String(), endpoint.Token)
	if err != nil {
		return err
	}
	if err := preparation.SetDeadline(deadline); err != nil {
		return err
	}
	// Hard-won: 9952f0845: preparation helpers in their own groups survived a closed login pane
	// The real managed Node probe owns this helper's separate group.
	// Its socket is a readiness barrier and a post-cancellation write
	// trigger: killing the group must close it without writing the file.
	err = func() error {
		note("opening the preparation login")
		terminal, err := httpClient.OpenLoginTerminal(ctx, "preparation", 80, 24)
		if err != nil {
			return err
		}
		defer terminal.Close()
		note("the preparation login is open; waiting for its helper")
		t.Logf("login ending=%d: waiting for helper readiness", ending)
		// Hard-won: #1607: on macOS the daemon's own Node probes connected first and
		// were taken for the login's helper, which nothing then killed.
		// Their connections stay open here; the daemon stops them.
		var otherProbes []net.Conn
		defer func() {
			for _, probe := range otherProbes {
				_ = probe.Close()
			}
		}()
		var helper *bufio.Reader
		var helperConn net.Conn
		var pid int
		for {
			stream, err := preparation.Accept()
			if err != nil {
				return err
			}
			if err := stream.SetDeadline(deadline); err != nil {
				_ = stream.Close()
				return err
			}
			reader := bufio.NewReader(stream)
			line, err := reader.ReadString('\n')
			if err != nil && !errors.Is(err, io.EOF) {
				_ = stream.Close()
				return err
			}
			reported, owner, ok := strings.Cut(strings.TrimSpace(line), " ")
			if !ok {
				_ = stream.Close()
				return fmt.Errorf("a helper reports its pid and its owner: %q", line)
			}
			if owner == "login" {
				pid, err = strconv.Atoi(reported)
				if err != nil {
					_ = stream.Close()
					return err
				}
				helper, helperConn = reader, stream
				break
			}
			t.Logf("login ending=%d: helper %s belongs to the daemon", ending, reported)
			otherProbes = append(otherProbes, stream)
		}
		defer helperConn.Close()
		note("the preparation helper is connected; ending the login")
		t.Logf("login ending=%d: helper connected", ending)
		if group, err := syscall.Getpgid(pid); err != nil || group != pid {
			return fmt.Errorf("preparation helper needs its own group: group %d, error %v, want %d", group, err, pid)
		}
		t.Logf("login ending=%d: helper ready pid=%d", ending, pid)
		switch ending {
		case 0:
			terminal.Close()
		case 1:
			if err := prepareUpgrade(ctx, t, metadata); err != nil {
				return err
			}
			terminal.Close()
		default:
			// Simulate daemon death: all duplicated masters close in
			// the kernel. Child cleanup cannot depend on a daemon wait.
			daemon.kill()
			daemon.wait()
			terminal.Close()
		}
		t.Logf("login ending=%d: waiting for helper EOF", ending)
		var one [1]byte
		if read, err := helper.Read(one[:]); read != 0 || !errors.Is(err, io.EOF) {
			return fmt.Errorf("the helper's connection did not end: read %d bytes, error %v", read, err)
		}
		_, _ = helperConn.Write([]byte("write"))
		t.Logf("login ending=%d: helper EOF received", ending)
		note("the preparation helper saw EOF; waiting for its group to exit")
		for syscall.Kill(-pid, 0) == nil {
			if err := ctx.Err(); err != nil {
				return err
			}
			time.Sleep(5 * time.Millisecond)
		}
		if exists(afterCancel) {
			return errors.New("cancelled preparation wrote after its owner exited")
		}
		return nil
	}()
	if err != nil || ending > 0 {
		return err
	}
	for mode := range 3 {
		disconnect := mode > 0
		if disconnect {
			if err := os.WriteFile(filepath.Join(home, "cancel"), nil, 0o666); err != nil {
				return err
			}
		}
		note(fmt.Sprintf("fixture mode %d: opening the terminal", mode))
		terminal, err := httpClient.OpenLoginTerminal(ctx, "fixture", 80, 24)
		if err != nil {
			return err
		}
		if err := loginMode(ctx, t, mode, disconnect, terminal, metadata, home, note); err != nil {
			terminal.Close()
			return err
		}
	}
	return nil
}

// loginMode is one pass of the Rust test's `for mode in 0..3` loop: an
// ordinary login of the daemon's profile (mode 0), or a login disconnected
// while its harness runs (mode 1 with the PTY input full, mode 2 with a
// handoff ending the terminal).
func loginMode(
	ctx context.Context,
	t *testing.T,
	mode int,
	disconnect bool,
	terminal *client.HttpLoginTerminal,
	metadata client.DaemonMetadata,
	home string,
	note func(string),
) error {
	var transcript []byte
	prompt := "Code: "
	if disconnect {
		prompt = "waiting"
	}
	for {
		output, err := terminal.NextOutput()
		if err != nil {
			return err
		}
		bytes, ok := output.(client.TerminalOutputBytes)
		if !ok {
			return fmt.Errorf("login failed before prompt: %+v; %s", output, strings.ToValidUTF8(string(transcript), "�"))
		}
		transcript = append(transcript, bytes.Bytes...)
		tail := transcript[max(0, len(transcript)-40):]
		note(fmt.Sprintf("fixture mode %d: waiting for the prompt; %d bytes so far, ending %q", mode, len(transcript), strings.ToValidUTF8(string(tail), "�")))
		if strings.HasSuffix(string(transcript), prompt) {
			break
		}
	}
	if disconnect {
		note(fmt.Sprintf("fixture mode %d: prompt seen; reading the harness child's pid", mode))
		text, err := os.ReadFile(filepath.Join(home, "child"))
		if err != nil {
			return err
		}
		child, err := strconv.Atoi(string(text))
		if err != nil {
			return err
		}
		if mode == 1 {
			// Fill the PTY input while the harness is not reading;
			// disconnect must still reach the process-group owner.
			note(fmt.Sprintf("fixture mode %d: sending 128 KiB of input the harness does not read", mode))
			if err := terminal.SendInput(ctx, client.TerminalInputBytes{Bytes: []byte(strings.Repeat("x", 131072))}); err != nil {
				return err
			}
		}
		if mode == 2 {
			note(fmt.Sprintf("fixture mode %d: preparing the daemon upgrade", mode))
			if err := prepareUpgrade(ctx, t, metadata); err != nil {
				return err
			}
			note(fmt.Sprintf("fixture mode %d: upgrade prepared; waiting for the terminal to end", mode))
		ended:
			for {
				output, err := terminal.NextOutput()
				if err != nil {
					// The daemon aborts disposable connection tasks on
					// handoff. The pane renders EOF as a retry notice.
					if !errors.Is(err, client.DaemonTransportLost{}) {
						return err
					}
					break ended
				}
				switch output := output.(type) {
				case client.TerminalOutputFailed:
					if !strings.Contains(output.Message, "retry Login") {
						return fmt.Errorf("the handoff failed the terminal without telling to retry Login: %q", output.Message)
					}
					break ended
				case client.TerminalOutputBytes:
				default:
					return fmt.Errorf("handoff did not end terminal: %+v", output)
				}
			}
		}
		input := terminal.Input()
		terminal.Close()
		note(fmt.Sprintf("fixture mode %d: terminal dropped; waiting for harness child %d to die", mode, child))
		for loginChildAlive(child) {
			if err := ctx.Err(); err != nil {
				return err
			}
			time.Sleep(10 * time.Millisecond)
		}
		if mode == 1 {
			note(fmt.Sprintf("fixture mode %d: child gone; checking the closed terminal refuses input", mode))
			err := input.SendInput(ctx, client.TerminalInputBytes{Bytes: []byte{'x'}})
			var refused *client.HttpApiError
			if !errors.As(err, &refused) {
				return fmt.Errorf("input to a disconnected login was not refused by the API: %v", err)
			}
			if refused.Status != 404 {
				return fmt.Errorf("input to a disconnected login answered %d, want 404", refused.Status)
			}
		}
		return nil
	}
	defer terminal.Close()
	if len(transcript) <= 131072 {
		return fmt.Errorf("the harness's first output was %d bytes, want more than 131072", len(transcript))
	}
	note(fmt.Sprintf("fixture mode %d: prompt seen; sending the resize and the code", mode))
	if err := terminal.SendInput(ctx, client.TerminalInputResize{Cols: 100, Rows: 40}); err != nil {
		return err
	}
	if err := terminal.SendInput(ctx, client.TerminalInputBytes{Bytes: []byte("daemon-code\n")}); err != nil {
		return err
	}
	note(fmt.Sprintf("fixture mode %d: code sent; waiting for the login to exit", mode))
	for {
		output, err := terminal.NextOutput()
		if err != nil {
			return err
		}
		switch output := output.(type) {
		case client.TerminalOutputBytes:
			transcript = append(transcript, output.Bytes...)
			continue
		case client.TerminalOutputExited:
			if output.Code != 0 {
				return fmt.Errorf("the login exited with %d: %s", output.Code, strings.ToValidUTF8(string(transcript), "�"))
			}
		case client.TerminalOutputFailed:
			return errors.New(output.Message)
		}
		break
	}
	credential, err := os.ReadFile(filepath.Join(home, "credential"))
	if err != nil {
		return err
	}
	if string(credential) != "daemon-code" {
		return fmt.Errorf("the harness saved %q, want %q", credential, "daemon-code")
	}
	size, err := os.ReadFile(filepath.Join(home, "size"))
	if err != nil {
		return err
	}
	if strings.TrimSpace(string(size)) != "40 100" {
		return fmt.Errorf("the harness saw a terminal of %q, want \"40 100\"", strings.TrimSpace(string(size)))
	}
	// The daemon was given its database's address, which can hold a password.
	if address, err := os.ReadFile(filepath.Join(home, "database")); err != nil || len(address) != 0 {
		return fmt.Errorf("the harness inherited the address of the database: %q, %v", address, err)
	}
	if !strings.Contains(string(transcript), "saved") {
		return fmt.Errorf("the transcript lacks \"saved\": %s", strings.ToValidUTF8(string(transcript), "�"))
	}
	return nil
}
