//go:build unix

// Command ptysmoke drives a built `mj` dashboard on a pseudo-terminal, as a
// person's terminal would, and checks what the terminal sees. It is the Go
// build's counterpart of two tests of mj-cli/tests/termination_pty.rs,
// dashboard_detach_restores_terminal_then_exits_promptly_with_final_message
// and sigterm_restores_real_pty_terminal: the dashboard comes up on the
// alternate screen, a detach chord (or SIGTERM) ends it, the terminal modes
// are given back in order, the terminal is in the modes it started in, and
// after a detach the message about the daemon it leaves behind is the last
// thing written.
//
// It uses a private instance (`--instance`), with configuration and data
// under a temporary directory, and stops that instance's daemon when it is
// done. It starts a daemon of the build it drives, so it never touches the
// default instance; it makes no model calls.
//
//	go/scripts/build.sh
//	go -C go run ./scripts/ptysmoke -mj bin/mj
//
// Other commands that open the dashboard end by SIGTERM; name the folder and
// the text that shows the dashboard is ready (the fixture has no Git author,
// so the Git identity dialog is what `go` and `simple` stop at):
//
//	go -C go run ./scripts/ptysmoke -mj bin/mj -only sigterm \
//	    -args "go /some/folder" -ready "Set up Git identity"
package main

import (
	"bytes"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/charmbracelet/x/vt"
	"github.com/charmbracelet/x/xpty"
)

const (
	columns, rows = 120, 40
	// The questions the program asks a terminal on entry, and the answers
	// of this one: a white background and device attributes, and no Kitty
	// keyboard protocol.
	backgroundQuery  = "\x1b]11;?\x1b\\\x1b[c"
	backgroundAnswer = "\x1b]11;rgb:ffff/ffff/ffff\x1b\\\x1b[?1;2c"
	keyboardQuery    = "\x1b[?u\x1b[?4m\x1b[c"
	keyboardAnswer   = "\x1b[?1;2c"
	// The dashboard's empty session list, which appears once it is ready.
	readyMarker = "No live session"
	// The detach chord: the prefix key, then q.
	detachChord = "\x02q"
	// What entering and leaving the alternate screen, and the mouse capture,
	// write.
	enterAlternateScreen = "\x1b[?1049h"
	leaveAlternateScreen = "\x1b[?1049l"
	disableMouseCapture  = "\x1b[?1006l\x1b[?1015l\x1b[?1003l\x1b[?1002l\x1b[?1000l"
	showCursor           = "\x1b[?25h"
)

// What the command line asked to run.
var (
	commandArguments string
	ready            string
	only             string
)

func main() {
	mj := flag.String("mj", "bin/mj", "the mj executable to drive (go/scripts/build.sh builds go/bin/mj)")
	instance := flag.String("instance", "pty-smoke", "the private instance to run the dashboard on")
	wait := flag.Duration("wait", 120*time.Second, "how long to wait for the dashboard to come up")
	keep := flag.Bool("keep", false, "keep the temporary directory and print where it is")
	flag.StringVar(&commandArguments, "args", "", "the arguments after --instance to start mj with, such as `go /some/folder`; the dashboard when empty")
	flag.StringVar(&ready, "ready", readyMarker, "the text on the screen that says the dashboard is ready")
	flag.StringVar(&only, "only", "", "run only the scenario of this name (detach or sigterm); the detach scenario expects the dashboard's own state")
	flag.Parse()
	if err := run(*mj, *instance, *wait, *keep); err != nil {
		fmt.Fprintf(os.Stderr, "ptysmoke: FAIL: %v\n", err)
		os.Exit(1)
	}
	fmt.Println("ptysmoke: ok")
}

// terminal is the pseudo-terminal and the screen the program's output
// builds.
type terminal struct {
	pty *xpty.UnixPty

	mu       sync.Mutex
	output   bytes.Buffer
	answered int
	screen   *vt.Emulator
}

// serve reads what the program writes, shows it on the screen, and answers
// the questions it asks.
func (t *terminal) serve() {
	chunk := make([]byte, 4096)
	for {
		n, err := t.pty.Master().Read(chunk)
		if n > 0 {
			t.mu.Lock()
			t.output.Write(chunk[:n])
			_, _ = t.screen.Write(chunk[:n])
			var answers []string
			for {
				pending := t.output.Bytes()[t.answered:]
				background := bytes.Index(pending, []byte(backgroundQuery))
				keyboard := bytes.Index(pending, []byte(keyboardQuery))
				if background >= 0 && (keyboard < 0 || background < keyboard) {
					t.answered += background + len(backgroundQuery)
					answers = append(answers, backgroundAnswer)
					continue
				}
				if keyboard >= 0 {
					t.answered += keyboard + len(keyboardQuery)
					answers = append(answers, keyboardAnswer)
					continue
				}
				break
			}
			t.mu.Unlock()
			for _, answer := range answers {
				if _, err := t.pty.Master().WriteString(answer); err != nil {
					return
				}
			}
		}
		if err != nil {
			return
		}
	}
}

func (t *terminal) written() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.output.String()
}

func (t *terminal) shown() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.screen.String()
}

// waitFor polls until condition holds, the program ends, or the wait is up.
func waitFor(what string, wait time.Duration, ended <-chan error, condition func() bool) error {
	deadline := time.Now().Add(wait)
	for !condition() {
		select {
		case err := <-ended:
			return fmt.Errorf("the program ended (%v) before %s", err, what)
		default:
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("timed out after %v waiting for %s", wait, what)
		}
		time.Sleep(20 * time.Millisecond)
	}
	return nil
}

// A scenario is a way of ending the dashboard.
type scenario struct {
	name string
	// end asks the running dashboard to end.
	end func(terminal *terminal, process *os.Process) error
	// afterwards checks what is on the terminal once the program has exited
	// and the terminal was given back; leave is where the alternate screen
	// was left.
	afterwards func(output string, leave int, instance string) error
}

var scenarios = []scenario{
	{
		name: "detach",
		end: func(terminal *terminal, _ *os.Process) error {
			_, err := terminal.pty.Master().WriteString(detachChord)
			return err
		},
		afterwards: func(output string, leave int, instance string) error {
			message := fmt.Sprintf("The Mjolnir daemon is still running with no active sessions. `mj --instance %s daemon stop` stops it.", instance)
			at := strings.Index(output[leave:], message)
			if at < 0 {
				return errors.New("the message about the daemon left running is missing after the terminal was given back")
			}
			if rest := strings.Trim(output[leave+at+len(message):], "\r\n"); rest != "" {
				return fmt.Errorf("the message was not the last output: %q follows it", rest)
			}
			return nil
		},
	},
	{
		name: "sigterm",
		end: func(_ *terminal, process *os.Process) error {
			return process.Signal(syscall.SIGTERM)
		},
		afterwards: func(string, int, string) error { return nil },
	},
}

func run(mj, instance string, wait time.Duration, keep bool) (err error) {
	if instance == "" || instance == "default" {
		return errors.New("-instance must name a private instance")
	}
	mj, err = filepath.Abs(mj)
	if err != nil {
		return err
	}
	if _, err := os.Stat(mj); err != nil {
		return fmt.Errorf("%w (build it with go/scripts/build.sh)", err)
	}
	root, err := os.MkdirTemp("", "mj-pty-smoke-")
	if err != nil {
		return err
	}
	defer func() {
		if keep {
			fmt.Printf("ptysmoke: kept %s\n", root)
			return
		}
		_ = os.RemoveAll(root)
	}()
	environment := environment(root)
	if err := writeFixture(root, instance); err != nil {
		return err
	}
	defer func() {
		// Whatever happened, leave nothing of the instance behind.
		stop := exec.Command(mj, "--instance", instance, "daemon", "stop")
		stop.Env = environment
		stop.Dir = root
		if output, stopErr := stop.CombinedOutput(); stopErr != nil && err == nil {
			err = fmt.Errorf("stop the instance's daemon: %v: %s", stopErr, output)
		}
	}()
	for _, scenario := range scenarios {
		if only != "" && !strings.EqualFold(only, scenario.name) {
			continue
		}
		fmt.Printf("ptysmoke: ending the dashboard by scenario %s\n", scenario.name)
		if err := runScenario(scenario, mj, instance, root, environment, wait); err != nil {
			return fmt.Errorf("%s: %w", scenario.name, err)
		}
	}
	return nil
}

// runScenario starts a dashboard on a new terminal, ends it as the scenario
// says, and checks the terminal afterwards.
func runScenario(scenario scenario, mj, instance, root string, environment []string, wait time.Duration) error {
	pty, err := xpty.NewUnixPty(columns, rows)
	if err != nil {
		return err
	}
	defer pty.Close() //nolint:errcheck // pseudo-terminal: closing it cannot lose data
	terminal := &terminal{pty: pty, screen: vt.NewEmulator(columns, rows)}
	defer terminal.screen.Close() //nolint:errcheck // in-memory terminal emulator: nothing is written
	// The emulator answers some questions on its own pipe; the answers that
	// matter are this terminal's.
	go func() { _, _ = io.Copy(io.Discard, terminal.screen) }()
	go terminal.serve()
	before, err := termiosOf(pty.Master())
	if err != nil {
		return err
	}

	command := exec.Command(mj, append([]string{"--instance", instance}, strings.Fields(commandArguments)...)...)
	command.Env = environment
	command.Dir = root
	if err := pty.Start(command); err != nil {
		return fmt.Errorf("start %s: %w", mj, err)
	}
	ended := make(chan error, 1)
	go func() { ended <- command.Wait() }()
	defer func() {
		if command.ProcessState == nil {
			_ = command.Process.Kill()
		}
	}()
	dump := func(err error) error {
		return fmt.Errorf("%w\n--- screen ---\n%s\n--- output tail ---\n%q", err, terminal.shown(), tail(terminal.written(), 2000))
	}

	if err := waitFor("the dashboard to be ready", wait, ended, func() bool {
		return strings.Contains(terminal.shown(), ready)
	}); err != nil {
		return dump(err)
	}
	fmt.Println("ptysmoke:   the dashboard is up")
	if !strings.Contains(terminal.written(), enterAlternateScreen) {
		return dump(errors.New("the dashboard never entered the alternate screen"))
	}

	if err := scenario.end(terminal, command.Process); err != nil {
		return err
	}
	var status error
	select {
	case status = <-ended:
	case <-time.After(30 * time.Second):
		return dump(errors.New("the dashboard did not exit"))
	}
	if status != nil {
		return dump(fmt.Errorf("the dashboard exited with %v", status))
	}
	// What the program wrote last has to reach the screen before it is read.
	time.Sleep(200 * time.Millisecond)
	fmt.Println("ptysmoke:   the dashboard exited 0")

	after, err := termiosOf(pty.Master())
	if err != nil {
		return err
	}
	if before != after {
		return dump(fmt.Errorf("the terminal was not given back in its own modes:\n before %+v\n after  %+v", before, after))
	}
	output := terminal.written()
	leave := strings.LastIndex(output, leaveAlternateScreen)
	mouse := strings.LastIndex(output, disableMouseCapture)
	if leave < 0 || mouse < 0 || mouse > leave {
		return dump(errors.New("mouse capture was not disabled before the alternate screen was left"))
	}
	if !strings.Contains(output[leave:], showCursor) {
		return dump(errors.New("the cursor was not shown again after the alternate screen was left"))
	}
	if err := scenario.afterwards(output, leave, instance); err != nil {
		return dump(err)
	}
	fmt.Println("ptysmoke:   the terminal was given back in the order it was taken")
	return nil
}

func tail(text string, n int) string {
	if len(text) > n {
		return text[len(text)-n:]
	}
	return text
}

// environment is the process environment with every MJ_ override dropped
// (inside a Mjolnir session they point at the live default instance) and the
// configuration and data roots under root, where the instance's directories
// then live.
func environment(root string) []string {
	var kept []string
	for _, entry := range os.Environ() {
		name, _, _ := strings.Cut(entry, "=")
		if strings.HasPrefix(name, "MJ_") || name == "XDG_CONFIG_HOME" || name == "XDG_DATA_HOME" || name == "TERM" {
			continue
		}
		kept = append(kept, entry)
	}
	return append(kept,
		"XDG_CONFIG_HOME="+filepath.Join(root, "config"),
		"XDG_DATA_HOME="+filepath.Join(root, "data"),
		"TERM=xterm-256color",
	)
}

// writeFixture writes what an installed, already-used instance has: a
// configuration with one profile, and a store file, so that the first-launch
// question and the first-run setup stay away (the fixture of
// mj-cli/tests/termination_pty.rs).
func writeFixture(root, instance string) error {
	configDirectory := filepath.Join(root, "config", "mjolnir", "instances", instance)
	dataDirectory := filepath.Join(root, "data", "mjolnir", "instances", instance)
	profileHome := filepath.Join(root, "codex-profile")
	for _, directory := range []string{configDirectory, dataDirectory, profileHome} {
		if err := os.MkdirAll(directory, 0o755); err != nil {
			return err
		}
	}
	config := fmt.Sprintf(`version = 1

[phone]
enabled = false

[profiles.codex]
kind = "codex"
home = %q
# Keep this independent from any Codex installation on the host.
environment = { PATH = "/mj-pty-smoke-no-executables" }

[bundles.hel]
primary_repo = "hel"

[[bundles.hel.repositories]]
id = "hel"
github = "BrokkAi/hel"
destination = "hel"

[targets.podman]
kind = "local-podman"
image = "ubuntu:24.04"
`, profileHome)
	if err := os.WriteFile(filepath.Join(configDirectory, "config.toml"), []byte(config), 0o600); err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(dataDirectory, "mj.sqlite3"), nil, 0o600)
}
