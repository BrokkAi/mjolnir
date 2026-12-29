//go:build linux || darwin

// Port of mj-cli/tests/termination_pty.rs: the real `mj` dashboard runs on a
// real pseudo-terminal against an isolated instance, answers terminal
// queries the way a terminal does, and is observed through the screen a user
// would see and the terminal modes it leaves behind.

package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/charmbracelet/x/xpty"
	"golang.org/x/sys/unix"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

// Empty-session text that appears after the combined dashboard is ready.
const readyMarker = "No live session"

const (
	// Fixture setup includes daemon initialization; interaction and exit remain bounded separately.
	startupTimeout = 30 * time.Second
	ptyTimeout     = 5 * time.Second
	// The fixture reports modifyOtherKeys level 1 before device attributes.
	deviceAttributesQuery    = "\x1b[?u\x1b[?4m\x1b[c"
	deviceAttributesResponse = "\x1b[>4;1m\x1b[?1;2c"
	// backgroundQuery is the terminal-background question mj asks first, and
	// backgroundResponse is this fixture terminal's answer: a white
	// background, then device attributes.
	backgroundQuery    = "\x1b]11;?\x1b\\\x1b[c"
	backgroundResponse = "\x1b]11;rgb:ffff/ffff/ffff\x1b\\\x1b[?1;2c"
	// launchRelease: a local-target fixture's launches wait in the daemon
	// until this file exists.
	launchRelease = "release-launch"
	// firstRunCheckRelease: a first-run fixture's doctor check waits until
	// this file exists.
	firstRunCheckRelease = "release-first-run-check"
	firstRunCheckStarted = "first-run-check-started"
)

// The detach chord: `ctrl+b` (byte 0x02) then `q`. The prefix is matched as
// Control on every platform, so this needs no per-platform encoding.
const quitKey = "\x02q"

// The create-session chord: the prefix then `c`.
const newSessionKey = "\x02c"

// mouseCaptureEnable and mouseCaptureDisable are the DECSET pairs the
// dashboard writes to switch mouse capture on and off. Both are single
// writes, so any one sequence stands for the whole switch.
var mouseCaptureEnable = []string{"\x1b[?1000h", "\x1b[?1002h", "\x1b[?1003h", "\x1b[?1015h", "\x1b[?1006h"}
var mouseCaptureDisable = []string{"\x1b[?1006l", "\x1b[?1015l", "\x1b[?1003l", "\x1b[?1002l", "\x1b[?1000l"}

// failer is what a fixture helper reports a failure to: Rust panics, a test
// of a helper's own failure supplies one that panics too.
type failer interface {
	Helper()
	Fatalf(format string, args ...any)
}

// lastIndex is the last offset at which any of sequences appears, so ordering
// against the alternate-screen leave does not depend on which one the write
// ended on.
func lastIndex(t failer, output string, sequences []string) int {
	t.Helper()
	last := -1
	for _, sequence := range sequences {
		if index := strings.LastIndex(output, sequence); index > last {
			last = index
		}
	}
	if last < 0 {
		t.Fatalf("missing mouse capture disable: %q", output)
	}
	return last
}

// reapChild is a process killed and reaped when its owner is dropped.
type reapChild struct {
	*child
}

func startReapChild(t testing.TB, command *exec.Cmd) *reapChild {
	t.Helper()
	if err := command.Start(); err != nil {
		t.Fatalf("spawn %s: %v", command.Path, err)
	}
	started := &child{command: command, done: make(chan struct{})}
	go func() {
		_ = command.Wait()
		started.state = command.ProcessState
		close(started.done)
	}()
	return &reapChild{started}
}

func readTermios(t failer, file *os.File) *unix.Termios {
	t.Helper()
	value, err := unix.IoctlGetTermios(int(file.Fd()), ioctlGetTermios)
	if err != nil {
		t.Fatalf("read termios: %v", err)
	}
	return value
}

// ptyReader is the read side of the fixture terminal. A real terminal takes
// a program's output as it is written; this does the same from its own
// goroutine, whatever the test is doing. A terminal that read only when the
// test polled made the dashboard's progress depend on the test's: a PTY
// holds little unread output (about 2KB on macOS, where Linux holds far
// more), so a frame written while the test slept, or read the store, blocked
// in its write until the next poll.
//
// The reader owns the master's read side and nothing else. What it has read
// waits in pending until the test takes it with drain, so the screen and the
// raw capture still belong to the test's goroutine alone.
type ptyReader struct {
	mu      sync.Mutex
	pending []byte
	failure error
	stop    atomic.Bool
	done    chan struct{}
}

// ptyReaders is the reader of each fixture terminal, by its master.
var ptyReaders sync.Map

func startPtyReader(master *os.File) *ptyReader {
	reader := &ptyReader{done: make(chan struct{})}
	fd := int(master.Fd())
	ptyReaders.Store(master, reader)
	go func() {
		defer close(reader.done)
		buffer := make([]byte, 4096)
		for !reader.stop.Load() {
			// The wait is bounded only so that stop is seen; output that
			// arrives ends it at once.
			polls := []unix.PollFd{{Fd: int32(fd), Events: unix.POLLIN}}
			ready, err := unix.Poll(polls, 20)
			if errors.Is(err, syscall.EINTR) || (err == nil && ready == 0) {
				continue
			}
			if err != nil {
				reader.fail(fmt.Errorf("poll PTY output: %w", err))
				return
			}
			n, err := unix.Read(fd, buffer)
			switch {
			case errors.Is(err, syscall.EINTR), errors.Is(err, syscall.EAGAIN):
				continue
			// Linux returns EIO when the slave side closes, and macOS reads
			// nothing: either way there is no more output.
			case errors.Is(err, syscall.EIO), err == nil && n == 0:
				return
			case err != nil:
				reader.fail(fmt.Errorf("read PTY output: %w", err))
				return
			}
			reader.mu.Lock()
			reader.pending = append(reader.pending, buffer[:n]...)
			reader.mu.Unlock()
		}
	}()
	return reader
}

func (r *ptyReader) fail(err error) {
	r.mu.Lock()
	r.failure = err
	r.mu.Unlock()
}

// take is what the program has written since the last take.
func (r *ptyReader) take() ([]byte, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	taken := r.pending
	r.pending = nil
	return taken, r.failure
}

// close stops the reader and waits for it, so the master can be closed with
// no read in flight on its descriptor.
func (r *ptyReader) close(master *os.File) {
	r.stop.Store(true)
	<-r.done
	ptyReaders.Delete(master)
}

// drain takes what the program has written, answering nothing. It never
// waits: the fixture terminal's reader has already read it.
func drain(t failer, master *os.File, output *ptyOutput) {
	t.Helper()
	reader, ok := ptyReaders.Load(master)
	if !ok {
		t.Fatalf("the PTY has no reader")
	}
	written, err := reader.(*ptyReader).take()
	output.extend(written)
	if err != nil {
		t.Fatalf("%v", err)
	}
}

func waitForReady(t failer, c *child, master *os.File, output *ptyOutput, marker string) {
	t.Helper()
	waitForOutputUntil(t, master, output, expectedOutput{kind: visible, marker: marker}, time.Now().Add(startupTimeout), c)
}

func waitForOutput(t failer, master *os.File, output *ptyOutput, marker string, deadline time.Time) {
	t.Helper()
	waitForOutputUntil(t, master, output, expectedOutput{kind: bytesSeen, marker: marker}, deadline, nil)
}

func waitForScreen(t failer, master *os.File, output *ptyOutput, marker string, deadline time.Time) {
	t.Helper()
	waitForOutputUntil(t, master, output, expectedOutput{kind: visible, marker: marker}, deadline, nil)
}

func waitForWizardClose(t failer, master *os.File, output *ptyOutput) {
	t.Helper()
	waitForOutputUntil(t, master, output, expectedOutput{kind: hidden, marker: "New session"}, time.Now().Add(ptyTimeout), nil)
}

type expectedKind int

const (
	bytesSeen expectedKind = iota
	visible
	hidden
)

// expectedOutput is what a wait is for: raw bytes the program wrote, text
// visible on the screen, or text gone from it.
type expectedOutput struct {
	kind   expectedKind
	marker string
}

func (e expectedOutput) String() string {
	name := [...]string{"Bytes", "Visible", "Hidden"}[e.kind]
	return fmt.Sprintf("%s(%q)", name, e.marker)
}

func (e expectedOutput) matches(output *ptyOutput) bool {
	switch e.kind {
	case bytesSeen:
		return bytes.Contains(output.raw, []byte(e.marker))
	case visible:
		return strings.Contains(output.screen.contents(), e.marker)
	default:
		return !strings.Contains(output.screen.contents(), e.marker)
	}
}

// answerTerminal does what the fixture terminal does whenever it is polled:
// take the program's output and answer the queries it has asked.
func answerTerminal(t failer, master *os.File, output *ptyOutput) {
	t.Helper()
	output.timeline.polled()
	drain(t, master, output)
	if output.backgroundQueryNeedsAnswer([]byte(backgroundQuery)) {
		if _, err := master.WriteString(backgroundResponse); err != nil {
			t.Fatalf("answer terminal background query: %v", err)
		}
		output.answeredBackgroundQuery = true
		output.timeline.note("answered the background query")
		now := time.Now()
		output.timeline.awaitingNextQuery = &now
	}
	if output.deviceQueryNeedsAnswer([]byte(deviceAttributesQuery)) {
		if _, err := master.WriteString(deviceAttributesResponse); err != nil {
			t.Fatalf("answer terminal device attributes query: %v", err)
		}
		output.answeredDeviceQuery = true
		output.timeline.note("answered the device attributes query")
		output.timeline.awaitingNextQuery = nil
	}
	// The dashboard asks its next question as soon as it has read the answer
	// to the first, within milliseconds. Record who holds the terminal while
	// it is still waiting, since by the time a test fails that has passed.
	if answered := output.timeline.awaitingNextQuery; answered != nil && time.Since(*answered) > 300*time.Millisecond {
		output.timeline.awaitingNextQuery = nil
		output.timeline.note("the background answer was still unread after 300ms: " + terminalSnapshot(master))
	}
}

// terminalSnapshot is who holds the fixture terminal and what it has not
// read: the evidence when bytes the fixture wrote do not reach the dashboard.
func terminalSnapshot(master *os.File) string {
	slavePath, err := slaveName(int(master.Fd()))
	if err != nil {
		return fmt.Sprintf("no terminal name: %v", err)
	}
	group, _ := unix.IoctlGetInt(int(master.Fd()), unix.TIOCGPGRP)
	snapshot := fmt.Sprintf("%s: foreground group %d", slavePath, group)
	slave, err := os.OpenFile(slavePath, os.O_RDWR|syscall.O_NOCTTY|syscall.O_NONBLOCK, 0)
	if err != nil {
		snapshot += fmt.Sprintf(", open: %v", err)
	} else {
		defer slave.Close()
		unread, _ := unix.IoctlGetInt(int(slave.Fd()), ioctlInputQueue)
		modes, modesErr := unix.IoctlGetTermios(int(slave.Fd()), ioctlGetTermios)
		if modesErr == nil {
			snapshot += fmt.Sprintf(", %d input bytes unread, canonical=%t echo=%t", unread,
				uint64(modes.Lflag)&unix.ICANON != 0, uint64(modes.Lflag)&unix.ECHO != 0)
		}
	}
	terminal := strings.TrimPrefix(slavePath, "/dev/")
	processes, err := core.RunWithInput(exec.Command("ps", "-axo", "pid,ppid,pgid,tpgid,stat,tty,command"), nil)
	if err != nil {
		return snapshot + fmt.Sprintf(", ps: %v", err)
	}
	for _, line := range strings.Split(string(processes.Stdout), "\n") {
		fields := strings.Fields(line)
		if len(fields) > 5 && fields[5] == terminal {
			snapshot += "\n    " + truncateRunes(line, 200)
		}
	}
	return snapshot
}

func truncateRunes(text string, limit int) string {
	runes := []rune(text)
	if len(runes) > limit {
		return string(runes[:limit])
	}
	return text
}

func waitForOutputUntil(t failer, master *os.File, output *ptyOutput, expected expectedOutput, deadline time.Time, startup *child) {
	t.Helper()
	started := time.Now()
	slow := false
	for {
		answerTerminal(t, master, output)
		if expected.matches(output) {
			return
		}
		// An interaction is answered within a frame or two. Record who holds
		// the terminal while this one is still unanswered.
		if startup == nil && !slow && time.Since(started) > 2*time.Second {
			slow = true
			output.timeline.note(fmt.Sprintf("%s not seen after 2s: %s", expected, terminalSnapshot(master)))
		}
		if startup != nil {
			if status := startup.tryWait(); status != nil {
				t.Fatalf("PTY child %d exited during startup with %s; expected %s; screen: %s; output: %q",
					startup.id(), status, expected, output.screen.contents(), output.raw)
			}
		}
		if !time.Now().Before(deadline) {
			phase := "interaction"
			if startup != nil {
				phase = "dashboard startup"
			}
			t.Fatalf("PTY child did not reach %s; phase: %s; the terminal %s; screen: %s; output: %q",
				expected, phase, output.timeline, output.screen.contents(), output.raw)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func waitForExit(t failer, c *child, master *os.File, output *ptyOutput, reason string) *os.ProcessState {
	t.Helper()
	deadline := time.Now().Add(ptyTimeout)
	for {
		drain(t, master, output)
		if status := c.tryWait(); status != nil {
			return status
		}
		if !time.Now().Before(deadline) {
			signalStatus := "unavailable"
			if status, err := os.ReadFile(fmt.Sprintf("/proc/%d/status", c.id())); err == nil {
				var kept []string
				for _, line := range strings.Split(string(status), "\n") {
					for _, prefix := range []string{"State:", "Threads:", "SigQ:", "SigPnd:", "ShdPnd:", "SigBlk:", "SigIgn:", "SigCgt:"} {
						if strings.HasPrefix(line, prefix) {
							kept = append(kept, line)
							break
						}
					}
				}
				signalStatus = strings.Join(kept, ", ")
			}
			t.Fatalf("PTY child did not exit after %s; process status: %s; output: %q", reason, signalStatus, output.raw)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// dashboardPty owns one terminal and child. Several launches can use the
// same daemon storage.
type dashboardPty struct {
	pty             *xpty.UnixPty
	master          *os.File
	originalTermios *unix.Termios
	child           *reapChild
	// reader takes the dashboard's output off the terminal as it is written.
	reader *ptyReader
	// output is everything the dashboard wrote, from its first byte: the
	// fixture reads and answers the terminal while it waits for the daemon.
	output  *ptyOutput
	storage *daemonStorage
}

func (d *dashboardPty) takeOutput() *ptyOutput {
	taken := d.output
	d.output = newPtyOutput()
	return taken
}

// drop tears down the whole fixture early, in the same order as test cleanup.
func (d *dashboardPty) drop() {
	d.closeTerminal()
	d.storage.close()
}

func (d *dashboardPty) closeTerminal() {
	if d.pty == nil {
		return
	}
	// On macOS a killed dashboard with unread terminal output cannot
	// finish exiting while the master is open.
	if d.reader != nil {
		d.reader.close(d.master)
	}
	_ = d.pty.Close()
	d.pty = nil
	if d.child != nil {
		d.child.kill()
	}
}

func spawnDashboardPty(t *testing.T) *dashboardPty {
	return spawnDashboardPtyWithIdleExit(t, true)
}

func spawnDashboardPtyWithIdleExit(t *testing.T, exitWhenIdle bool) *dashboardPty {
	return spawnDashboardPtyFixture(t, exitWhenIdle, false)
}

func spawnDashboardPtyFixture(t *testing.T, exitWhenIdle, pendingSession bool) *dashboardPty {
	return spawnDashboardPtyWithLocalTarget(t, exitWhenIdle, pendingSession, false)
}

func spawnDashboardPtyWithLocalTarget(t *testing.T, exitWhenIdle, pendingSession, localTarget bool) *dashboardPty {
	return spawnDashboardPtyWithPrefix(t, exitWhenIdle, pendingSession, localTarget, nil)
}

func spawnDashboardPtyWithPrefix(t *testing.T, exitWhenIdle, pendingSession, localTarget bool, prefix *string) *dashboardPty {
	return spawnDashboardPtyWithSetup(t, exitWhenIdle, pendingSession, localTarget, prefix, setupDone)
}

// setup is what the fixture installation says about first-run setup when
// the dashboard asks its daemon.
type setup int

const (
	// setupDone is an existing installation: a written configuration and no
	// marker.
	setupDone setup = iota
	// setupFirstRun is a new installation whose setup is pending.
	setupFirstRun
	// setupAnswerHeld is an existing installation whose setup marker is a
	// named pipe, so the daemon cannot answer whether setup is due until the
	// test writes it.
	setupAnswerHeld
)

func spawnDashboardPtyWithSetup(t *testing.T, exitWhenIdle, pendingSession, localTarget bool, prefix *string, mode setup) *dashboardPty {
	return spawnDashboardPtyWithSetupAndArgs(t, exitWhenIdle, pendingSession, localTarget, prefix, nil, mode, nil)
}

func spawnDashboardPtyWithSetupAndArgs(t *testing.T, exitWhenIdle, pendingSession, localTarget bool, prefix *string, theme core.ThemeChoice, mode setup, args []string) *dashboardPty {
	t.Helper()
	storage, command := dashboardPtyCommand(t, exitWhenIdle, pendingSession, localTarget, prefix, theme, mode, args)
	return startDashboardPty(t, storage, command)
}

// dashboardPtyCommand prepares an isolated installation and the command that
// opens its dashboard.
func dashboardPtyCommand(t *testing.T, exitWhenIdle, pendingSession, localTarget bool, prefix *string, theme core.ThemeChoice, mode setup, args []string) (*daemonStorage, *exec.Cmd) {
	t.Helper()
	root := newTempRoot(t, "mj-pty-")
	configDirectory := filepath.Join(root, "config/hel")
	dataDirectory := filepath.Join(root, "data/hel")
	storage := newDaemonStorage(t, root, configDirectory, dataDirectory)
	configRoot := filepath.Join(root, "config")
	mustMkdirAll(t, filepath.Join(configRoot, "hel"))
	mustWrite(t, filepath.Join(configRoot, "hel/config.toml"), []byte(`version = 1

[phone]
enabled = false

[profiles.codex]
kind = "codex"
home = "/profiles/codex"
# Keep this terminal test independent from any Codex installation on the host.
environment = { PATH = "/hel-termination-test-no-executables" }

[bundles.hel]
primary_repo = "hel"

[[bundles.hel.repositories]]
id = "hel"
github = "BrokkAi/hel"
destination = "hel"

[targets.podman]
kind = "local-podman"
image = "ubuntu:24.04"
`), 0o666)
	// This fixture represents an installed Codex profile. Keep its home
	// inside the isolated test tree so availability checks see a real home.
	profileHome := filepath.Join(root, "codex-profile")
	mustMkdirAll(t, profileHome)
	// Every fixture here stands for a machine that has run a daemon, which is
	// what keeps the first-launch placement question away. A setup marker
	// alone does not: `mj setup` writes one without starting a daemon.
	dataDirectory = filepath.Join(root, "data/hel")
	mustMkdirAll(t, dataDirectory)
	mustWrite(t, filepath.Join(dataDirectory, "mj.sqlite3"), nil, 0o666)
	configPath := filepath.Join(configRoot, "hel/config.toml")
	editConfig := func(edit func(config *core.Config)) {
		t.Helper()
		config, err := core.ConfigLoadFrom(configPath)
		if err != nil {
			t.Fatal(err)
		}
		edit(&config)
		if err := config.SaveTo(configPath); err != nil {
			t.Fatal(err)
		}
	}
	editConfig(func(config *core.Config) {
		profile := config.Profiles["codex"]
		profile.Home = profileHome
		config.Profiles["codex"] = profile
	})
	if prefix != nil {
		editConfig(func(config *core.Config) { config.Keys.Prefix = *prefix })
	}
	if theme != nil {
		editConfig(func(config *core.Config) { config.Theme = theme })
	}
	if localTarget {
		home := filepath.Join(root, "codex")
		mustMkdirAll(t, home)
		mustWrite(t, filepath.Join(home, "auth.json"), []byte(`{"OPENAI_API_KEY":"test-key"}`), 0o600)
		// This test checks session creation, not a real Node/Codex install.
		tools := filepath.Join(root, "tools")
		mustMkdirAll(t, tools)
		core.InstallFakeCommand(tools, "node", "#!/bin/sh\nexit 0\n")
		// The daemon's launch preflight runs npm after registering the
		// session. Every launch waits there until the test releases it, so
		// each is still in progress whatever the load. The daemon waits for
		// these commands on its blocking pool, so holding both launches
		// leaves the fixture's two async workers serving the dashboard.
		release := filepath.Join(root, launchRelease)
		core.InstallFakeCommand(tools, "npm",
			fmt.Sprintf("#!/bin/sh\nwhile [ ! -e '%s' ]; do /bin/sleep 0.05; done\nexit 0\n", release))
		editConfig(func(config *core.Config) {
			profile := config.Profiles["codex"]
			profile.Home = home
			profile.Environment.Insert("PATH", tools)
			config.Profiles["codex"] = profile
			config.Targets = map[string]core.TargetTemplate{}
			// Exercise target selection even when the host has no container engines.
			// With just one usable target, the wizard correctly skips that step.
			for _, id := range []string{"localhost", "localhost-alternative"} {
				config.Targets[id] = core.TargetTemplateLocalBare{}
			}
		})
	}
	marker := filepath.Join(root, "data/hel/setup-state")
	if mode == setupAnswerHeld {
		mustMkdirAll(t, filepath.Join(root, "data/hel"))
		if err := syscall.Mkfifo(marker, 0o600); err != nil {
			t.Fatalf("create the setup marker pipe: %v", err)
		}
	}
	if mode == setupFirstRun {
		mustWrite(t, configPath, []byte("version = 14\n[phone]\nenabled = false\n\n[targets.docker]\nkind = \"docker\"\nmachine = \"local\"\nimage = \"ubuntu:24.04\"\n"), 0o666)
		mustMkdirAll(t, filepath.Dir(marker))
		mustWrite(t, marker, []byte("pending\n"), 0o666)
		tools := filepath.Join(root, "first-run-tools")
		mustMkdirAll(t, tools, filepath.Join(root, ".codex"), filepath.Join(root, ".claude"))
		core.InstallFakeCommand(tools, "codex", "#!/bin/sh\nexit 0\n")
		core.InstallFakeCommand(tools, "claude", "#!/bin/sh\nexit 1\n")
		// Hold the doctor image check after setup completes, so the welcome
		// remains interactive while the first-run checks are in progress.
		// Docker, unlike local Podman, is checked on Linux and macOS hosts.
		core.InstallFakeCommand(tools, "docker", fmt.Sprintf(
			"#!/bin/sh\ncase \"$1\" in\n  info) echo '{\"ServerVersion\":\"27.0.0\",\"OSType\":\"linux\"}' ;;\n  image) : > '%s'; while [ ! -e '%s' ]; do /bin/sleep 0.05; done; exit 1 ;;\n  *) exit 1 ;;\nesac\n",
			filepath.Join(root, firstRunCheckStarted), filepath.Join(root, firstRunCheckRelease)))
		// Platform detection is part of first-run setup, and this fixture
		// deliberately gives the child a restricted PATH.
		core.InstallFakeCommand(tools, "uname", "#!/bin/sh\nprintf 'Linux x86_64\\n'\n")
		for _, name := range []string{"node", "npm"} {
			core.InstallFakeCommand(tools, name, "#!/bin/sh\necho 24.0.0\n")
		}
	}
	var seededWorkspace *string
	if pendingSession {
		database := filepath.Join(root, "data/hel/mj.sqlite3")
		workspace, err := store.CreateWorkspaceAt(database, "Pending session test")
		if err != nil {
			t.Fatal(err)
		}
		// A durable session that the manager cannot yet adopt. No provider or
		// container process is needed to exercise the dashboard wait path.
		var session core.SessionRecord
		if err := json.Unmarshal([]byte(fmt.Sprintf(`{
			"id": "pending-session", "workspace_id": %q,
			"title": "Pending session", "harness_kind": "codex",
			"last_profile": "codex", "bundle_id": "hel", "target_template_id": "podman",
			"state": "running", "created_at": "2026-09-07T00:00:00Z", "updated_at": "2026-09-07T00:00:00Z"
		}`, workspace.ID)), &session); err != nil {
			t.Fatal(err)
		}
		state := core.NewStateState()
		state.Sessions.Insert(session.ID, session)
		if err := store.SaveStateTo(database, &state); err != nil {
			t.Fatal(err)
		}
		seededWorkspace = &workspace.Name
	}
	// These tests exercise dashboard lifecycle, not worker execution. An explicit
	// failing worker keeps startup independent of installed workers and avoids
	// copying and hashing large debug binaries for every parallel fixture. It
	// carries this build's stamp, because a mismatched override is an error.
	worker := filepath.Join(root, "fixture-worker")
	core.InstallFakeWorkerFrom(fakeWorkerDispatcher(t), root, "fixture-worker", "#!/bin/sh\necho 'PTY fixture cannot launch workers' >&2\nexit 1\n")
	command := mjCommand(t)
	setEnv(command, "MJ_WORKER_BINARY", worker)
	// Every launch detects agent profiles from HOME and PATH, so no fixture
	// may see the host's own agent homes or installed agent commands.
	var tools string
	if mode == setupFirstRun {
		tools = filepath.Join(root, "first-run-tools")
	} else {
		tools = filepath.Join(root, "fixture-tools")
		mustMkdirAll(t, tools)
		// Startup probes use these host commands, including the storage
		// capacity script and process scan. Keep PATH isolated from agents.
		for _, name := range []string{"uname", "git", "sh", "awk", "dirname", "ps"} {
			found, err := exec.LookPath(name)
			if err != nil {
				t.Fatalf("find host %s: %v", name, err)
			}
			if err := os.Symlink(found, filepath.Join(tools, name)); err != nil {
				t.Fatal(err)
			}
		}
	}
	agentIsolationUnder(t, root).apply(command)
	// These tests assert the bytes the real dashboard paints, so a host-wide
	// NO_COLOR setting must not turn every frame monochrome.
	unsetEnv(command, "NO_COLOR")
	// A failing fixture prints its logs; this adds how long the dashboard
	// waited for the terminal's background and what it received.
	setEnv(command, "RUST_LOG", "info,mj::terminal_background=debug")
	setEnv(command, "PATH", tools)
	command.Args = append(command.Args, "--instance", "terminal-regression")
	command.Args = append(command.Args, args...)
	ownTestDaemons(command)
	if seededWorkspace != nil {
		command.Args = append(command.Args, "--workspace", *seededWorkspace)
	}
	command.Dir = root
	setEnv(command, "MJ_CONFIG_DIR", filepath.Join(configRoot, "hel"))
	setEnv(command, "MJ_DATA_DIR", filepath.Join(root, "data/hel"))
	if exitWhenIdle {
		setEnv(command, "MJ_DAEMON_EXIT_WHEN_IDLE", "1")
	} else {
		unsetEnv(command, "MJ_DAEMON_EXIT_WHEN_IDLE")
		unsetEnv(command, "HEL_DAEMON_EXIT_WHEN_IDLE")
	}
	return storage, command
}

// openDashboardPty runs command on a terminal of its own, which answers
// nothing until the test does.
//
// Each dashboard owns its controlling terminal. On macOS a session leader's
// exit can invalidate the slave descriptor, even when the daemon stays up.
func openDashboardPty(t *testing.T, storage *daemonStorage, command *exec.Cmd) *dashboardPty {
	t.Helper()
	pty, err := xpty.NewUnixPty(ptyColumns, ptyRows)
	if err != nil {
		t.Fatalf("create PTY: %v", err)
	}
	master, slave := pty.Master(), pty.Slave()
	fixture := &dashboardPty{pty: pty, master: master, storage: storage, output: newPtyOutput()}
	// newDaemonStorage registered its cleanup first, so all the dashboards
	// using this instance are reaped before the store is removed.
	t.Cleanup(fixture.closeTerminal)
	fixture.originalTermios = readTermios(t, slave)
	command.Stdin, command.Stdout, command.Stderr = slave, slave, slave
	if command.SysProcAttr == nil {
		command.SysProcAttr = &syscall.SysProcAttr{Setsid: true, Setctty: true, Ctty: 0}
	}
	fixture.child = startReapChild(t, command)
	fixture.reader = startPtyReader(master)
	return fixture
}

// startDashboardPty is openDashboardPty, answering the terminal's questions
// until the dashboard's daemon runs.
func startDashboardPty(t *testing.T, storage *daemonStorage, command *exec.Cmd) *dashboardPty {
	t.Helper()
	fixture := openDashboardPty(t, storage, command)
	master, output := fixture.master, fixture.output
	// The dashboard starts its daemon in the background. Handing this fixture
	// over before that daemon owns the store would let teardown finish first,
	// and the daemon would then recreate the storage that teardown removed.
	// Meanwhile the fixture keeps acting as the terminal: the dashboard asks
	// for the background before its daemon is ready, and waits two seconds.
	if !storage.waitUntilOwnedWhile(time.Now().Add(30*time.Second), func() { answerTerminal(t, master, output) }) {
		t.Fatal("daemon never took the fixture store")
	}
	output.timeline.note("the daemon took the store")
	return fixture
}

func TestScreenWaitsFollowCursorRedrawsAndDoNotMatchErasedText(t *testing.T) {
	output := newPtyOutput()
	data := bytes.Repeat([]byte("\x1b[1;1Hworking"), 6000)
	data = append(data, "\x1b[2J\x1b[5;10HNew\x1b[5;14Hworkspace\x1b[6;10Hcafé"...)
	if len(data) <= 65536 {
		t.Fatalf("the fixture is only %d bytes", len(data))
	}
	// Small chunks split both escape sequences and UTF-8 characters.
	for start := 0; start < len(data); start += 7 {
		output.extend(data[start:min(start+7, len(data))])
	}
	if (expectedOutput{kind: bytesSeen, marker: "New workspace"}).matches(output) {
		t.Fatal("the raw bytes contain the contiguous text")
	}
	if !(expectedOutput{kind: visible, marker: "New workspace"}).matches(output) {
		t.Fatal("the screen does not show the redrawn text")
	}
	if !strings.Contains(output.screen.contents(), "café") {
		t.Fatal("the screen lost a split UTF-8 character")
	}

	output.clear()
	if len(output.raw) != 0 {
		t.Fatal("clear kept the raw capture")
	}
	if !(expectedOutput{kind: visible, marker: "New workspace"}).matches(output) {
		t.Fatal("clear forgot the screen cells")
	}
	output.extend([]byte("\x1b[5;10H\x1b[K"))
	if !(expectedOutput{kind: hidden, marker: "New workspace"}).matches(output) {
		t.Fatal("erased text still matches")
	}
	if !strings.Contains(output.screen.contents(), "café") {
		t.Fatal("erasing a row removed another")
	}
}

func TestAnOpenTerminalAutomaticallyReexecsAfterAnUpgrade(t *testing.T) {
	fixture := spawnDashboardPtyWithIdleExit(t, false)
	output := fixture.takeOutput()
	waitForReady(t, fixture.child.child, fixture.master, output, readyMarker)
	output.clear()
	metadataPath := filepath.Join(fixture.storage.path(), "data/hel/daemon.json")
	metadata := readDaemonMetadata(t, metadataPath)
	// Advertise a newer release while retaining the real daemon and executable.
	// This drives the actual keep-alive, terminal teardown, exec, and restore.
	metadata.BuildVersion = "999.0.0"
	encoded, err := json.Marshal(metadata)
	if err != nil {
		t.Fatal(err)
	}
	if err := core.AtomicWrite(metadataPath, encoded); err != nil {
		t.Fatal(err)
	}
	waitForOutput(t, fixture.master, output, "reconnecting this terminal", time.Now().Add(startupTimeout))
	waitForScreen(t, fixture.master, output, readyMarker, time.Now().Add(startupTimeout))
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		drain(t, fixture.master, output)
		if fixture.child.tryWait() != nil {
			t.Fatal("the upgraded terminal exited")
		}
		time.Sleep(20 * time.Millisecond)
	}
	if count := strings.Count(output.String(), "reconnecting this terminal"); count != 1 {
		t.Fatalf("the same daemon must not cause an exec loop: %d reconnects", count)
	}
	handoff := filepath.Join(fixture.storage.path(), "data/hel/terminal-upgrades", fmt.Sprintf("%d.json", fixture.child.id()))
	if exists(handoff) {
		t.Fatal("the replacement must consume its handoff")
	}
	if _, err := fixture.master.WriteString(quitKey); err != nil {
		t.Fatal(err)
	}
	status := waitForExit(t, fixture.child.child, fixture.master, output, "quit upgraded terminal")
	if !status.Success() {
		t.Fatalf("the upgraded terminal exited with %s", status)
	}
	if got, want := stableLocalFlags(uint64(readTermios(t, fixture.master).Lflag)), stableLocalFlags(uint64(fixture.originalTermios.Lflag)); got != want {
		t.Fatalf("local flags %#x, want %#x", got, want)
	}
}

func TestPanickingDashboardFixtureReapsTheDashboardBeforeRemovingStorage(t *testing.T) {
	fixture := spawnDashboardPty(t)
	output := fixture.takeOutput()
	waitForReady(t, fixture.child.child, fixture.master, output, readyMarker)
	root := fixture.storage.path()
	pid := int(fixture.child.id())
	// The fixture is dropped while the panic unwinds, as a Rust value is.
	var panicked any
	func() {
		defer func() { panicked = recover() }()
		defer fixture.drop()
		panic("exercise dashboard fixture unwinding")
	}()
	if panicked == nil {
		t.Fatal("the fixture scope did not panic")
	}
	if exists(root) {
		t.Fatal("dashboard fixture storage survived cleanup")
	}
	// The owned dashboard child must have been killed and reaped by its guard.
	if err := syscall.Kill(pid, 0); !errors.Is(err, syscall.ESRCH) {
		t.Fatalf("kill(%d, 0) = %v, want ESRCH", pid, err)
	}
}

// Auto asks the terminal for its background before reading any input. The
// fixture terminal reports white, so the dashboard paints Light's panels and
// never Midnight's, and the reply is not typed into the screen.
func TestAutoThemePaintsLightOnATerminalThatReportsAWhiteBackground(t *testing.T) {
	fixture := spawnDashboardPtyWithSetupAndArgs(t, true, false, false, nil, core.ThemeChoiceAuto{}, setupDone, nil)
	output := fixture.takeOutput()
	waitForReady(t, fixture.child.child, fixture.master, output, readyMarker)
	painted := func(background string) bool { return bytes.Contains(output.raw, []byte(background)) }
	if !painted("48;2;251;250;247m") {
		t.Fatalf("Light's panel surface was never painted; the terminal %s; output: %q", output.timeline, output.raw)
	}
	if painted("48;2;22;27;30m") {
		t.Fatalf("Midnight's panel surface was painted; output: %q", output.raw)
	}
	if screen := output.screen.contents(); strings.Contains(screen, "rgb:") {
		t.Fatalf("the reply reached the screen: %s", screen)
	}
}

func TestFixtureTeardownBeforeTheDashboardIsReadyRemovesItsStorage(t *testing.T) {
	// Tearing down as soon as the daemon owns the store can catch it before it
	// publishes the metadata a stop request needs. Leaving it running there is
	// what leaked one storage directory for every interrupted terminal test.
	fixture := spawnDashboardPty(t)
	root := fixture.storage.path()
	fixture.drop()
	// Removal is not enough on its own: a daemon that outlives teardown
	// recreates the tree it needs, which left storage behind even when
	// teardown reported success.
	for range 20 {
		if exists(root) {
			t.Fatalf("fixture storage survived or returned after teardown: %s", root)
		}
		time.Sleep(25 * time.Millisecond)
	}
}

func TestEmptyWorkspaceWaitsForExplicitNewBeforeCreatingASession(t *testing.T) {
	fixture := spawnDashboardPtyWithLocalTarget(t, false, false, true)
	master, output, root := fixture.master, fixture.output, fixture.storage.path()
	// Declared after the fixture so that it drops first: the daemon's held
	// launches must finish before teardown stops it, even when this fails.
	heldLaunch := releaseOnDrop(t, filepath.Join(root, launchRelease))
	database := filepath.Join(root, "data/hel/mj.sqlite3")
	waitForReady(t, fixture.child.child, master, output, readyMarker)
	// Ordinary background ticks must leave
	// the workspace empty until the user explicitly starts work.
	time.Sleep(1100 * time.Millisecond)
	drain(t, master, output)
	state, err := store.LoadStateFrom(database)
	if err != nil {
		t.Fatal(err)
	}
	if state.Sessions.Len() != 0 {
		t.Fatal("a background tick created a session")
	}
	write := func(text string) {
		t.Helper()
		if _, err := master.WriteString(text); err != nil {
			t.Fatal(err)
		}
	}
	// A path reaches a terminal program as one paste. Typed as keys it costs
	// a frame for each, and the temporary directory's path is as long as the
	// host makes it: 74 keys on macOS, where a busy runner drew them in more
	// time than the wait for the next step allows.
	paste := func(text string) {
		t.Helper()
		write("\x1b[200~" + text + "\x1b[201~")
	}
	write(newSessionKey)
	waitForScreen(t, master, output, "New session · 1/3 target", time.Now().Add(ptyTimeout))
	// The sole profile is skipped; the fixture has two raw targets to choose
	// between, so Target remains. The project still requires its real path.
	write("\r")
	waitForScreen(t, master, output, "New session · 2/3 local project", time.Now().Add(ptyTimeout))
	project, err := core.EvalSymlinks(root)
	if err != nil {
		t.Fatal(err)
	}
	paste(project)
	write("\r")
	waitForScreen(t, master, output, "New session · 3/3 review", time.Now().Add(ptyTimeout))
	write("\r")
	deadline := time.Now().Add(ptyTimeout)
	var session core.SessionRecord
	for {
		drain(t, master, output)
		if exists(database) {
			if state, err := store.LoadStateFrom(database); err == nil {
				if first := firstSession(&state, ""); first != nil {
					if state.Sessions.Len() != 1 {
						t.Fatalf("%d sessions", state.Sessions.Len())
					}
					session = *first
					break
				}
			}
		}
		if !time.Now().Before(deadline) {
			t.Fatalf("first session was not created: %s", output.String())
		}
		time.Sleep(10 * time.Millisecond)
	}
	if session.LastProfile != "codex" {
		t.Fatalf("last profile = %q", session.LastProfile)
	}
	if session.TargetTemplateID != "localhost" {
		t.Fatalf("target = %q", session.TargetTemplateID)
	}
	if session.ProjectDirectory == nil || *session.ProjectDirectory != project {
		t.Fatalf("project directory = %v, want %q", session.ProjectDirectory, project)
	}
	workspaces, err := store.ListWorkspacesFrom(database)
	if err != nil {
		t.Fatal(err)
	}
	if len(workspaces) != 1 {
		t.Fatalf("%d workspaces", len(workspaces))
	}
	if workspaces[0].ID != session.WorkspaceID {
		t.Fatalf("workspace %q, session workspace %q", workspaces[0].ID, session.WorkspaceID)
	}
	if workspaces[0].Name != filepath.Base(root) {
		t.Fatalf("workspace name %q, want %q", workspaces[0].Name, filepath.Base(root))
	}
	rendered := output.String()
	if strings.Contains(rendered, "Welcome to Mjolnir setup") {
		t.Fatal("the setup welcome opened")
	}
	// Startup opens the combined dashboard directly; no standalone workspace
	// selector or Open/New picker is interposed before the wizard.
	if strings.Contains(rendered, "Open workspace") {
		t.Fatal("a workspace picker was interposed")
	}

	// The durable record can precede the next rendered frame. Synchronize
	// the next command with the visible wizard closing after submission.
	waitForWizardClose(t, master, output)

	// New remains explicit and uses the same choices whether the first
	// launch is pending or its failed provisional session has been removed.
	// This second invocation uses the same explicit shortcut.
	output.clear()
	write(newSessionKey)
	waitForScreen(t, master, output, "New session · 1/3 target", time.Now().Add(ptyTimeout))
	write("\r")
	waitForScreen(t, master, output, "New session · 2/3 local project", time.Now().Add(ptyTimeout))
	// Hard-won: 10e6a4981: recent launch metadata can prefill the second form before this input.
	write("\x15")
	paste(project)
	write("\r")
	waitForScreen(t, master, output, "New session · 3/3 review", time.Now().Add(ptyTimeout))
	write("\r")
	deadline = time.Now().Add(ptyTimeout)
	var created core.SessionRecord
	for {
		drain(t, master, output)
		state, err := store.LoadStateFrom(database)
		if err != nil {
			t.Fatal(err)
		}
		var others []core.SessionRecord
		for other := range state.Sessions.Values() {
			if other.ID != session.ID {
				others = append(others, *other)
			}
		}
		if len(others) > 1 {
			t.Fatal("one New key created multiple sessions")
		}
		if len(others) == 1 {
			created = others[0]
			break
		}
		if !time.Now().Before(deadline) {
			t.Fatalf("one New key did not create a session: %s", output.String())
		}
		time.Sleep(10 * time.Millisecond)
	}
	if created.WorkspaceID != session.WorkspaceID {
		t.Fatalf("workspace %q, want %q", created.WorkspaceID, session.WorkspaceID)
	}
	if !equalStringPointers(created.ProjectDirectory, session.ProjectDirectory) {
		t.Fatalf("project directory %v, want %v", created.ProjectDirectory, session.ProjectDirectory)
	}
	if created.LastProfile != "codex" {
		t.Fatalf("last profile = %q", created.LastProfile)
	}
	if created.TargetTemplateID != "localhost" {
		t.Fatalf("target = %q", created.TargetTemplateID)
	}
	if created.DraftInput != "" {
		t.Fatalf("draft input = %q", created.DraftInput)
	}
	if strings.Contains(output.String(), "What would you like to do?") {
		t.Fatal("the dashboard asked what to do")
	}

	waitForWizardClose(t, master, output)

	// Both launches are still running in the daemon, which owns them from
	// registration on. Quitting must release the terminal without waiting
	// for them.
	write(quitKey)
	if !waitForExit(t, fixture.child.child, master, output, "startup quit").Success() {
		t.Fatal("the dashboard did not exit successfully")
	}
	heldLaunch()
}

func equalStringPointers(a, b *string) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}

// firstSession is a session of state other than the one named skip.
func firstSession(state *core.StateState, skip string) *core.SessionRecord {
	for id, session := range state.Sessions.All() {
		if id != skip {
			return session
		}
	}
	return nil
}

// releaseOnDrop lets a fake command that the fixture holds finish when the
// returned function runs, and at the latest when the test ends.
func releaseOnDrop(t testing.TB, path string) func() {
	t.Helper()
	release := func() { _ = os.WriteFile(path, nil, 0o666) }
	t.Cleanup(release)
	return release
}

// requireRestoredFlags checks that the dashboard left the terminal's own
// modes, not the raw ones it ran with.
func requireRestoredFlags(t *testing.T, master *os.File, before *unix.Termios) {
	t.Helper()
	after := readTermios(t, master)
	if after.Iflag != before.Iflag || after.Oflag != before.Oflag ||
		stableLocalFlags(uint64(after.Lflag)) != stableLocalFlags(uint64(before.Lflag)) {
		t.Fatalf("restored terminal flags = %#x %#x %#x, want %#x %#x %#x",
			after.Iflag, after.Oflag, after.Lflag, before.Iflag, before.Oflag, before.Lflag)
	}
}

func TestSigtermRestoresRealPtyTerminal(t *testing.T) {
	fixture := spawnDashboardPty(t)
	master, output, before := fixture.master, fixture.output, fixture.originalTermios

	waitForReady(t, fixture.child.child, master, output, readyMarker)
	if err := syscall.Kill(int(fixture.child.id()), syscall.SIGTERM); err != nil {
		t.Fatalf("send SIGTERM to PTY child: %v", err)
	}
	status := waitForExit(t, fixture.child.child, master, output, "SIGTERM")
	drain(t, master, output)

	if !status.Success() {
		t.Fatalf("PTY child exit: %s", status)
	}
	requireRestoredFlags(t, master, before)

	text := output.String()
	if !strings.Contains(text, "\x1b[?1049h") {
		t.Fatalf("missing alternate-screen enter: %q", text)
	}
	if !strings.Contains(text, "\x1b[?1049l") {
		t.Fatalf("missing alternate-screen leave: %q", text)
	}
	// Mouse capture is unconditional, and the dashboard turns it on with
	// button, drag, and SGR tracking in one write.
	for _, sequence := range mouseCaptureEnable {
		if !strings.Contains(text, sequence) {
			t.Fatalf("missing mouse capture enable %q: %q", sequence, text)
		}
	}
	disableMouseCapture := lastIndex(t, text, mouseCaptureDisable)
	leaveScreen := strings.LastIndex(text, "\x1b[?1049l")
	if leaveScreen < 0 {
		t.Fatalf("missing alternate-screen leave: %q", text)
	}
	enableKeys := strings.Index(text, "\x1b[>4;2m")
	restoreKeys := strings.Index(text, "\x1b[>4;1m")
	if enableKeys < 0 || restoreKeys <= enableKeys || restoreKeys >= leaveScreen {
		t.Fatalf("modifyOtherKeys was not raised to 2 and restored to 1 before leaving the alternate screen: %q", text)
	}
	if disableMouseCapture >= leaveScreen {
		t.Fatalf("mouse capture was disabled after leaving the alternate screen: %q", text)
	}
	if !strings.Contains(text, "\x1b[?25h") {
		t.Fatalf("missing cursor restoration: %q", text)
	}
}

func TestControlBackslashPrefixDetachesFromARealTerminal(t *testing.T) {
	prefix := `ctrl+\`
	fixture := spawnDashboardPtyWithPrefix(t, true, false, false, &prefix)
	output := fixture.takeOutput()
	waitForReady(t, fixture.child.child, fixture.master, output, readyMarker)
	// The actual byte emitted by a traditional terminal for Ctrl+backslash.
	if _, err := fixture.master.WriteString("\x1cq"); err != nil {
		t.Fatalf("send configured detach chord: %v", err)
	}
	status := waitForExit(t, fixture.child.child, fixture.master, output, "Ctrl+backslash q")
	if !status.Success() {
		t.Fatalf("PTY child exit: %s", status)
	}
}

func TestSimpleModeDetachesOnDirectCtrlQAndNeverClaimsCtrlB(t *testing.T) {
	directory, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	fixture := spawnDashboardPtyWithSetupAndArgs(t, true, false, true, nil, nil, setupDone, []string{"simple", directory})
	output := fixture.takeOutput()
	// The launch notices replace each other within milliseconds; the session
	// row stays, and shows the launch went ahead without a wizard.
	waitForReady(t, fixture.child.child, fixture.master, output, "Conversation 1")

	// This is the old detach chord. In Simple mode Ctrl+B reaches the focused
	// surface, so q is ordinary prompt text and the dashboard stays alive.
	if _, err := fixture.master.WriteString("\x02q"); err != nil {
		t.Fatalf("send the normal prefix sequence: %v", err)
	}
	time.Sleep(250 * time.Millisecond)
	if fixture.child.tryWait() != nil {
		t.Fatal("Ctrl+B must not act as a Mjolnir prefix")
	}

	// Ctrl+Q is the direct Simple mode detach command.
	if _, err := fixture.master.WriteString("\x11"); err != nil {
		t.Fatalf("send direct simple detach: %v", err)
	}
	status := waitForExit(t, fixture.child.child, fixture.master, output, "simple Ctrl+Q")
	if !status.Success() {
		t.Fatalf("PTY child exit: %s", status)
	}
}

// The daemon refuses a managed worktree in a folder without a Git commit
// (#2738). Simple mode has no setting to turn it off, so it starts the
// conversation in the folder and says so in full on an 80-column footer, and
// a committed repository still gets its own worktree (#2838).
func TestSimpleModeStartsInAFolderWithoutACommitAndSaysSo(t *testing.T) {
	const direct = "this conversation edits the folder directly."
	for _, kind := range []string{"plain", "unborn", "committed"} {
		t.Run(kind, func(t *testing.T) {
			directory := t.TempDir()
			git := func(args ...string) {
				command := exec.Command("git", append([]string{"-C", directory}, args...)...)
				command.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "LC_ALL=C")
				if output, err := command.CombinedOutput(); err != nil {
					t.Fatalf("git %v: %v: %s", args, err, output)
				}
			}
			note := "No Git repo: " + direct
			switch kind {
			case "unborn":
				note = "No Git commit yet: " + direct
				git("init", "-q")
			case "committed":
				git("init", "-q")
				git("-c", "user.name=t", "-c", "user.email=t@example.invalid", "commit", "-q", "--allow-empty", "-m", "first")
			}
			fixture := spawnDashboardPtyWithSetupAndArgs(t, true, false, true, nil, nil, setupDone, []string{"simple", directory})
			output := fixture.takeOutput()
			deadline := time.Now().Add(startupTimeout)
			for {
				answerTerminal(t, fixture.master, output)
				screen := output.screen.contents()
				if strings.Contains(screen, "Launch failed") {
					t.Fatalf("simple mode refused the launch:\n%s", screen)
				}
				registered := strings.Contains(screen, "Conversation 1")
				if kind == "committed" {
					if strings.Contains(screen, direct) {
						t.Fatalf("a committed repository lost its worktree:\n%s", screen)
					}
					// With no creation change to report, the footer shows the launch status.
					if registered && strings.Contains(screen, "Launching") {
						break
					}
				} else if registered && strings.Contains(screen, note) {
					break
				}
				if fixture.child.tryWait() != nil || time.Now().After(deadline) {
					t.Fatalf("simple mode did not launch with the expected notice:\n%s", screen)
				}
				time.Sleep(10 * time.Millisecond)
			}
			if _, err := fixture.master.WriteString("\x11"); err != nil {
				t.Fatalf("send direct simple detach: %v", err)
			}
			if status := waitForExit(t, fixture.child.child, fixture.master, output, "simple Ctrl+Q"); !status.Success() {
				t.Fatalf("PTY child exit: %s", status)
			}
		})
	}
}

// Hard-won: 69ada9be4: a fresh daemon could miss the detach count deadline.
func TestDashboardDetachRestoresTerminalThenExitsPromptlyWithFinalMessage(t *testing.T) {
	const reattachMessage = "The Mjolnir daemon is still running with no active sessions. " +
		"`mj --instance=terminal-regression daemon stop` stops it."
	// This assertion is about leaving the daemon behind, so it must not race an
	// idle-exit daemon disappearing while the dashboard counts its sessions.
	fixture := spawnDashboardPtyWithIdleExit(t, false)
	master, output, before := fixture.master, fixture.output, fixture.originalTermios
	waitForReady(t, fixture.child.child, master, output, readyMarker)

	// The detach chord. Escape belongs to the composer and to modals now; it
	// no longer quits, and the prefix key is what starts this sequence.
	if _, err := master.WriteString(quitKey); err != nil {
		t.Fatalf("send the quit key: %v", err)
	}
	status := waitForExit(t, fixture.child.child, master, output, "dashboard quit")
	drain(t, master, output)

	if !status.Success() {
		t.Fatalf("PTY child exit: %s", status)
	}
	requireRestoredFlags(t, master, before)

	text := output.String()
	leaveScreen := strings.LastIndex(text, "\x1b[?1049l")
	if leaveScreen < 0 {
		t.Fatalf("missing alternate-screen leave: %q", text)
	}
	disableMouseCapture := lastIndex(t, text, mouseCaptureDisable)
	if disableMouseCapture >= leaveScreen {
		t.Fatalf("mouse capture was disabled after leaving the alternate screen: %q", text)
	}
	message := strings.Index(text, reattachMessage)
	if message < 0 {
		t.Fatalf("missing reattachment message: %q", text)
	}
	if leaveScreen >= message {
		t.Fatalf("reattachment message appeared before terminal restoration: %q", text)
	}
	if got := strings.TrimRight(text[message:], "\r\n"); got != reattachMessage {
		t.Fatalf("reattachment message was not the final output: %q", got)
	}
}

// holdSetupAnswer waits until the daemon of a setupAnswerHeld fixture is
// answering whether setup is due, and holds that answer until the returned
// pipe is written or closed.
func holdSetupAnswer(t *testing.T, fixture *dashboardPty, output *ptyOutput) *os.File {
	t.Helper()
	marker := filepath.Join(fixture.storage.path(), "data/hel/setup-state")
	// A pipe opens for writing only once it has a reader, which is the daemon
	// answering the dashboard. Holding it open keeps the daemon waiting.
	deadline := time.Now().Add(ptyTimeout)
	for {
		pipe, err := os.OpenFile(marker, os.O_WRONLY|syscall.O_NONBLOCK, 0)
		if err == nil {
			return pipe
		}
		if !errors.Is(err, syscall.ENXIO) {
			t.Fatalf("open the setup marker pipe: %v", err)
		}
		if !time.Now().Before(deadline) {
			t.Fatal("the dashboard never asked its daemon whether setup is due")
		}
		answerTerminal(t, fixture.master, output)
		time.Sleep(10 * time.Millisecond)
	}
}

// Hard-won: #2281: a quitting dashboard ignored every key, so an operation
// that never ended kept it open until it was killed from outside.
func TestCtrlCEndsAQuitThatIsStuckAndRestoresTheTerminal(t *testing.T) {
	fixture := spawnDashboardPtyWithSetupAndArgs(t, true, false, false, nil, nil, setupAnswerHeld, nil)
	master, before := fixture.master, fixture.originalTermios
	output := fixture.takeOutput()
	waitForReady(t, fixture.child.child, master, output, readyMarker)
	answer := holdSetupAnswer(t, fixture, output)
	defer answer.Close()
	write := func(keys string) {
		t.Helper()
		if _, err := master.WriteString(keys); err != nil {
			t.Fatal(err)
		}
	}
	write(quitKey)
	waitForScreen(t, master, output, "Ctrl-C exits now; this may not be saved. Waiting for first-run setup", time.Now().Add(ptyTimeout))
	// Any other key may be a stray one, and must not abandon a save: Ctrl+C
	// with another modifier (Ctrl+Shift+C is Copy in many terminals), `q`, and
	// Escape.
	for _, key := range []string{"\x1b[99;6u", "\x1b[99;7u", "\x1b\x03", "q", "\x1b"} {
		write(key)
	}
	time.Sleep(500 * time.Millisecond)
	drain(t, master, output)
	if fixture.child.tryWait() != nil {
		t.Fatal("only Ctrl-C may end the quit early")
	}

	pressed := time.Now()
	write("\x03")
	status := waitForExit(t, fixture.child.child, master, output, "Ctrl-C while quitting")
	// Well under the shortest wait the ordinary exit would have had here.
	if took := time.Since(pressed); took > 4*time.Second {
		t.Fatalf("Ctrl-C took %s to end the dashboard", took)
	}
	drain(t, master, output)
	if status.ExitCode() != 1 {
		t.Fatalf("PTY child exit: %s, want status 1", status)
	}
	requireRestoredFlags(t, master, before)
	text := output.String()
	leaveScreen := strings.LastIndex(text, "\x1b[?1049l")
	message := strings.Index(text, "Exited without waiting for: first-run setup. Changes may not have been saved.")
	if disableMouseCapture := lastIndex(t, text, mouseCaptureDisable); disableMouseCapture >= leaveScreen || leaveScreen >= message {
		t.Fatalf("mouse capture off at %d, alternate screen left at %d, message at %d: %q", disableMouseCapture, leaveScreen, message, text)
	}
}

// Hard-won: #2312: a repeated termination signal ended the dashboard at once and left the shell in raw mode on the alternate screen.
func TestARepeatedSignalEndsAStuckQuitAndRestoresTheTerminal(t *testing.T) {
	const leaveScreen = "\x1b[?1049l"
	for _, test := range []struct {
		first, second syscall.Signal
	}{
		{syscall.SIGTERM, syscall.SIGTERM},
		{syscall.SIGINT, syscall.SIGINT},
		// A hangup says the terminal is gone, so nothing is written to it. If
		// it is still there, raw mode is off all the same.
		{syscall.SIGTERM, syscall.SIGHUP},
	} {
		t.Run(fmt.Sprintf("%s then %s", test.first, test.second), func(t *testing.T) {
			fixture := spawnDashboardPtyWithSetupAndArgs(t, true, false, false, nil, nil, setupAnswerHeld, nil)
			master := fixture.master
			output := fixture.takeOutput()
			waitForReady(t, fixture.child.child, master, output, readyMarker)
			answer := holdSetupAnswer(t, fixture, output)
			defer answer.Close()
			pid := int(fixture.child.id())
			if err := syscall.Kill(pid, test.first); err != nil {
				t.Fatal(err)
			}
			waitForScreen(t, master, output, "Waiting for first-run setup", time.Now().Add(ptyTimeout))
			if err := syscall.Kill(pid, test.second); err != nil {
				t.Fatal(err)
			}
			status := waitForExit(t, fixture.child.child, master, output, "the second signal")
			if want := 128 + int(test.second); status.ExitCode() != want {
				t.Fatalf("PTY child exit: %s, want status %d", status, want)
			}
			requireRestoredFlags(t, master, fixture.originalTermios)
			if test.second == syscall.SIGHUP {
				drain(t, master, output)
				if text := output.String(); strings.Contains(text, leaveScreen) {
					t.Fatalf("a hangup wrote to the terminal: %q", text)
				}
				return
			}
			waitForOutput(t, master, output, leaveScreen+"\x1b[?25h", time.Now().Add(ptyTimeout))
			// Neither a frame nor the ordinary quit's message follows.
			text := output.String()
			left := strings.LastIndex(text, leaveScreen)
			if after := text[left+len(leaveScreen):]; after != "\x1b[?25h" {
				t.Fatalf("after leaving the alternate screen the dashboard wrote %q", after)
			}
			if disabled := lastIndex(t, text, mouseCaptureDisable); disabled >= left {
				t.Fatalf("mouse capture off at %d, alternate screen left at %d: %q", disabled, left, text)
			}
		})
	}
}

// waitForQuestion waits until the dashboard has asked its terminal question,
// and leaves it unanswered.
func (d *dashboardPty) waitForQuestion(t *testing.T, question string) {
	t.Helper()
	for deadline := time.Now().Add(startupTimeout); ; time.Sleep(time.Millisecond) {
		drain(t, d.master, d.output)
		if strings.Contains(d.output.String(), question) {
			return
		}
		if status := d.child.tryWait(); status != nil {
			t.Fatalf("mj exited with %s before asking %q: %q", status, question, d.output.raw)
		}
		if time.Now().After(deadline) {
			t.Fatalf("mj never asked %q: %q", question, d.output.raw)
		}
	}
}

// Hard-won: #2338: a termination signal while the dashboard waited for the terminal's answers left the shell in raw mode.
// Hard-won: #2354: a Ctrl-C typed during that wait was discarded, and the dashboard opened.
func TestASignalWhileTheDashboardTakesTheTerminalRestoresIt(t *testing.T) {
	const background, keyboard = backgroundQuery, deviceAttributesQuery
	for _, test := range []struct {
		name       string
		unanswered string
		// signal is sent to mj, or Ctrl-C is typed when it is zero.
		signal syscall.Signal
		args   []string
	}{
		{"background, SIGTERM", background, syscall.SIGTERM, nil},
		{"background, SIGINT", background, syscall.SIGINT, nil},
		{"background, SIGHUP", background, syscall.SIGHUP, nil},
		{"keyboard, SIGTERM", keyboard, syscall.SIGTERM, nil},
		{"keyboard, SIGINT", keyboard, syscall.SIGINT, nil},
		{"keyboard, SIGHUP", keyboard, syscall.SIGHUP, nil},
		// Without the splash the terminal is taken once the daemon runs and
		// this client is attached to it.
		{"no splash, SIGTERM", background, syscall.SIGTERM, []string{"--no-splash"}},
		{"background, Ctrl-C", background, 0, nil},
		{"keyboard, Ctrl-C", keyboard, 0, nil},
		{"no splash, Ctrl-C", background, 0, []string{"--no-splash"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			storage, command := dashboardPtyCommand(t, true, false, false, nil, nil, setupDone, test.args)
			// The splash needs a terminal that shows Unicode.
			setEnv(command, "LC_ALL", "C.UTF-8")
			setEnv(command, "TERM", "xterm-256color")
			fixture := openDashboardPty(t, storage, command)
			master, output := fixture.master, fixture.output
			fixture.waitForQuestion(t, background)
			if test.unanswered == keyboard {
				if _, err := master.WriteString(backgroundResponse); err != nil {
					t.Fatal(err)
				}
				fixture.waitForQuestion(t, keyboard)
			}
			before := output.String()
			if test.signal == 0 {
				if _, err := master.WriteString("\x03"); err != nil {
					t.Fatal(err)
				}
			} else if err := syscall.Kill(int(fixture.child.id()), test.signal); err != nil {
				t.Fatal(err)
			}
			status := waitForExit(t, fixture.child.child, master, output, test.name)
			drain(t, master, output)
			after := strings.TrimPrefix(output.String(), before)
			requireRestoredFlags(t, master, fixture.originalTermios)
			if test.signal == syscall.SIGHUP {
				if want := 128 + int(syscall.SIGHUP); status.ExitCode() != want {
					t.Fatalf("PTY child exit: %s, want status %d", status, want)
				}
				if after != "" {
					t.Fatalf("a hangup wrote to the terminal: %q", after)
				}
				return
			}
			if !status.Success() {
				t.Fatalf("PTY child exit: %s", status)
			}
			// The alternate screen was not entered, so it is not left either.
			if strings.Contains(output.String(), "\x1b[?1049") {
				t.Fatalf("the interrupted start touched the alternate screen: %q", output.raw)
			}
		})
	}
}

// A terminal that accepts no output blocks the start inside a write. One
// signal must end it all the same, and a second must not make that worse.
func TestASignalEndsAStartWhoseTerminalAcceptsNoOutput(t *testing.T) {
	for _, signals := range [][]syscall.Signal{{syscall.SIGTERM}, {syscall.SIGTERM, syscall.SIGINT}} {
		t.Run(fmt.Sprint(signals), func(t *testing.T) {
			storage, command := dashboardPtyCommand(t, true, false, false, nil, nil, setupDone, nil)
			fixture := openDashboardPty(t, storage, command)
			master, output := fixture.master, fixture.output
			fixture.waitForQuestion(t, backgroundQuery)
			slave := int(fixture.pty.Slave().Fd())
			if err := stopOutput(slave); err != nil {
				t.Fatal(err)
			}
			defer func() { _ = resumeOutput(slave) }()
			// The answer sends the start on to its next question, whose write
			// blocks.
			if _, err := master.WriteString(backgroundResponse); err != nil {
				t.Fatal(err)
			}
			time.Sleep(300 * time.Millisecond)
			for sent, signal := range signals {
				err := syscall.Kill(int(fixture.child.id()), signal)
				// macOS takes the write without blocking, so the first signal
				// may already have ended the start. It reports a process that
				// ended as missing before it is reaped.
				if sent > 0 && errors.Is(err, syscall.ESRCH) {
					break
				}
				if err != nil {
					t.Fatal(err)
				}
				time.Sleep(200 * time.Millisecond)
			}
			status := waitForExit(t, fixture.child.child, master, output, "signals during a blocked start")
			// The two ways out may finish in either order.
			forced := len(signals) > 1 && status.ExitCode() == 128+int(syscall.SIGINT)
			if !status.Success() && !forced {
				t.Fatalf("PTY child exit: %s", status)
			}
			requireRestoredFlags(t, master, fixture.originalTermios)
		})
	}
}

func TestForegroundedDashboardRestoresModesChangedWhileStopped(t *testing.T) {
	storage, command := dashboardPtyCommand(t, true, false, false, nil, nil, setupDone, nil)
	// Act as a job-control shell so we can observe the exact stop signal
	// and give mj the foreground without restoring modes on its behalf.
	const shell = `import os, signal, subprocess, sys, termios
job = subprocess.Popen(sys.argv[1:], preexec_fn=os.setpgrp)
def abort(signum, frame):
    sys.exit(1)
signal.signal(signal.SIGTERM, abort)
try:
    _, status = os.waitpid(job.pid, os.WUNTRACED)
    if not os.WIFSTOPPED(status) or os.WSTOPSIG(status) != signal.SIGTTOU:
        sys.exit("expected SIGTTOU, got wait status %d" % status)
    modes = termios.tcgetattr(0)
    modes[0] ^= termios.ICRNL
    termios.tcsetattr(0, termios.TCSANOW, modes)
    os.tcsetpgrp(0, job.pid)
    os.killpg(job.pid, signal.SIGCONT)
    sys.exit(job.wait())
finally:
    job.kill()
    job.wait()`
	python, err := exec.LookPath("python3")
	if err != nil {
		t.Fatal(err)
	}
	command.Args = append([]string{python, "-c", shell, command.Path}, command.Args[1:]...)
	command.Path = python
	fixture := openDashboardPty(t, storage, command)
	t.Cleanup(func() {
		if fixture.child.tryWait() == nil {
			_ = fixture.child.command.Process.Signal(syscall.SIGTERM)
			<-fixture.child.done
		}
	})
	master, output := fixture.master, fixture.output
	waitForReady(t, fixture.child.child, master, output, readyMarker)
	if modes := readTermios(t, master); modes.Lflag&(unix.ICANON|unix.ECHO) != 0 {
		t.Fatalf("foreground dashboard did not enter raw mode: %#x", modes.Lflag)
	}
	if _, err := master.WriteString(quitKey); err != nil {
		t.Fatal(err)
	}
	if status := waitForExit(t, fixture.child.child, master, output, "dashboard quit"); !status.Success() {
		t.Fatalf("dashboard quit: %s", status)
	}
	want := *fixture.originalTermios
	want.Iflag ^= unix.ICRNL
	requireRestoredFlags(t, master, &want)
}

// The terminal stops a start in the background (`mj &`) before raw mode.
// A signal must still end it, as `kill %1` does by sending the signal and
// a continue so that it arrives.
func TestASignalEndsAStartInTheBackground(t *testing.T) {
	for _, signal := range []syscall.Signal{syscall.SIGTERM, syscall.SIGHUP} {
		t.Run(signal.String(), func(t *testing.T) {
			storage, command := dashboardPtyCommand(t, true, false, false, nil, nil, setupDone, nil)
			pidFile := filepath.Join(storage.path(), "mj-pid")
			// wait also returns for a job that was stopped, so the shell waits
			// until mj is gone.
			const shell = `set -m
exec 2>/dev/null
"$@" &
echo $! >"$0.new"
mv "$0.new" "$0"
while :; do
	wait $!
	status=$?
	kill -0 $! || exit $status
	sleep 0.05
done`
			command.Args = append([]string{"/bin/sh", "-c", shell, pidFile, command.Path}, command.Args[1:]...)
			command.Path = "/bin/sh"
			// The shell needs mv and sleep, which the fixture's own PATH
			// leaves out.
			setEnv(command, "PATH", os.Getenv("PATH"))
			fixture := openDashboardPty(t, storage, command)
			master, output := fixture.master, fixture.output
			var pid int
			for deadline := time.Now().Add(startupTimeout); ; time.Sleep(10 * time.Millisecond) {
				if text, err := os.ReadFile(pidFile); err == nil {
					if pid, err = strconv.Atoi(strings.TrimSpace(string(text))); err != nil {
						t.Fatal(err)
					}
					state, _ := exec.Command("ps", "-o", "stat=", "-p", strconv.Itoa(pid)).Output()
					if strings.HasPrefix(strings.TrimSpace(string(state)), "T") {
						break
					}
				}
				if time.Now().After(deadline) {
					t.Fatalf("mj was not stopped in the background: %s", terminalSnapshot(master))
				}
			}
			t.Cleanup(func() {
				if t.Failed() {
					_ = syscall.Kill(pid, syscall.SIGKILL)
				}
			})
			if err := syscall.Kill(pid, signal); err != nil {
				t.Fatal(err)
			}
			// The terminal may stop mj again before the signal is acted on.
			for deadline := time.Now().Add(ptyTimeout); fixture.child.tryWait() == nil && time.Now().Before(deadline); time.Sleep(50 * time.Millisecond) {
				_ = syscall.Kill(pid, syscall.SIGCONT)
			}
			status := waitForExit(t, fixture.child.child, master, output, signal.String()+" in the background")
			if want := 128 + int(signal); status.ExitCode() != want {
				t.Fatalf("the shell reported %s, want status %d", status, want)
			}
			requireRestoredFlags(t, master, fixture.originalTermios)
		})
	}
}

// A closed terminal hangs up on the dashboard and takes no more modes or
// output. The dashboard must end then, not wait for either. One whose terminal
// is not its controlling terminal gets no hangup, only the end of its input.
func TestTheDashboardEndsWhenItsTerminalCloses(t *testing.T) {
	for _, test := range []struct {
		name                      string
		running, quitting, hangup bool
	}{
		{"running=false", false, false, true},
		{"running=true", true, false, true},
		{"running=true, no hangup", true, false, false},
		// The quit is waiting for work that has not finished.
		{"quitting, no hangup", true, true, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			mode := setupDone
			if test.quitting {
				mode = setupAnswerHeld
			}
			storage, command := dashboardPtyCommand(t, true, false, false, nil, nil, mode, nil)
			var fixture *dashboardPty
			if !test.hangup {
				command.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
			}
			if test.running {
				fixture = startDashboardPty(t, storage, command)
				waitForReady(t, fixture.child.child, fixture.master, fixture.output, readyMarker)
			} else {
				fixture = openDashboardPty(t, storage, command)
				fixture.waitForQuestion(t, backgroundQuery)
			}
			if test.quitting {
				answer := holdSetupAnswer(t, fixture, fixture.output)
				defer answer.Close()
				if _, err := fixture.master.WriteString(quitKey); err != nil {
					t.Fatal(err)
				}
				waitForScreen(t, fixture.master, fixture.output, "Waiting for first-run setup", time.Now().Add(ptyTimeout))
			}
			t.Cleanup(fixture.child.kill)
			fixture.reader.close(fixture.master)
			if err := fixture.pty.Close(); err != nil {
				t.Fatal(err)
			}
			fixture.pty = nil
			select {
			case <-fixture.child.done:
			case <-time.After(ptyTimeout):
				t.Fatal("mj outlived its terminal")
			}
			// Exiting for the signal races with exiting for the failed
			// terminal, so either status is right, but not a success.
			if status := fixture.child.tryWait(); status.Success() {
				t.Fatalf("PTY child exit: %s", status)
			}
		})
	}
}

// Hard-won: dbb46cc7c: every start opened the first-run welcome until the
// daemon said it was not needed, and keys typed meanwhile went to that dialog.
func TestKeysReachTheDashboardWhileTheDaemonChecksForAFirstRun(t *testing.T) {
	fixture := spawnDashboardPtyWithSetupAndArgs(t, true, false, false, nil, nil, setupAnswerHeld, nil)
	output := fixture.takeOutput()
	waitForReady(t, fixture.child.child, fixture.master, output, readyMarker)
	answer := holdSetupAnswer(t, fixture, output)
	defer answer.Close()
	output.clear()
	// As in the test below: Shift-Tab reaches the workspace pane's hamburger
	// and Enter opens workspace management.
	if _, err := fixture.master.WriteString("\x1b[Z\r"); err != nil {
		t.Fatalf("open workspace management: %v", err)
	}
	waitForScreen(t, fixture.master, output, "New workspace", time.Now().Add(ptyTimeout))
	if _, err := answer.WriteString("complete\n"); err != nil {
		t.Fatalf("let the daemon answer: %v", err)
	}
}

// Hard-won: 4c85e1d39c: waiting to record the workspace at startup blocked a dashboard for 67 seconds.
func TestDashboardOpensWhileWritesAreBlockedAndRemembersWorkspaceOnExit(t *testing.T) {
	fixture := spawnDashboardPtyWithIdleExit(t, false)
	write := func(keys string) {
		t.Helper()
		if _, err := fixture.master.WriteString(keys); err != nil {
			t.Fatal(err)
		}
	}
	quit := func() {
		t.Helper()
		write(quitKey)
		if status := waitForExit(t, fixture.child.child, fixture.master, fixture.output, "dashboard quit"); !status.Success() {
			t.Fatalf("dashboard quit: %s", status)
		}
		fixture.closeTerminal()
	}
	waitForReady(t, fixture.child.child, fixture.master, fixture.output, readyMarker)
	quit()

	// Reuse the running daemon. Creation and daemon startup both need writes.
	previous := fixture.child.command
	inInstance := func(args ...string) *exec.Cmd {
		command := mjCommand(t, previous.Args[1:]...)
		command.Args = append(command.Args, args...)
		command.Dir, command.Env = previous.Dir, previous.Env
		return command
	}
	if result := runCaptured(t, inInstance("workspaces", "create", "Other")); !result.Status.Success() {
		t.Fatalf("create workspace: %s", result.Stderr)
	}
	db := openSQLite(t, filepath.Join(fixture.storage.data, "mj.sqlite3"))
	const opened = "SELECT last_opened_at FROM workspaces WHERE name = ?"
	before := queryString(t, db, opened, "Other")
	reopen := func(args ...string) {
		t.Helper()
		fixture = startDashboardPty(t, fixture.storage, inInstance(args...))
		waitForReady(t, fixture.child.child, fixture.master, fixture.output, readyMarker)
	}
	func() {
		executeBatch(t, db, "BEGIN IMMEDIATE")
		defer executeBatch(t, db, "ROLLBACK")
		reopen("--workspace", "Other")
		write("\x1b[Z\r")
		waitForScreen(t, fixture.master, fixture.output, "New workspace", time.Now().Add(ptyTimeout))
	}()
	write("\x1b")
	waitForOutputUntil(t, fixture.master, fixture.output, expectedOutput{kind: hidden, marker: "New workspace"}, time.Now().Add(ptyTimeout), nil)
	write("\x02" + "1") // Switch to the first tab, named after the mj-pty- directory.
	quit()
	first := filepath.Base(previous.Dir)
	if after := queryString(t, db, opened, first); after <= before {
		t.Fatalf("exit did not remember %q: %s <= %s", first, after, before)
	}
	reopen()
	quit()
	if after := queryString(t, db, opened, "Other"); after != before {
		t.Fatalf("opening Other or reopening the dashboard changed its timestamp: %s -> %s", before, after)
	}
}

func TestWorkspaceManagerTerminatesWithoutLeavingAndReopeningTheDashboard(t *testing.T) {
	fixture := spawnDashboardPtyWithIdleExit(t, false)
	master, output, before := fixture.master, fixture.output, fixture.originalTermios
	waitForReady(t, fixture.child.child, master, output, readyMarker)
	output.clear()
	// Shift-Tab from the Sessions pane lands on the workspace pane's pinned
	// hamburger, which opens management inside the existing terminal. The
	// command palette no longer lists the command, because that button is the
	// visible way to run it.
	if _, err := master.WriteString("\x1b[Z"); err != nil {
		t.Fatalf("focus the workspace hamburger: %v", err)
	}
	if _, err := master.WriteString("\r"); err != nil {
		t.Fatalf("run the Workspaces command: %v", err)
	}
	waitForScreen(t, master, output, "Workspaces", time.Now().Add(ptyTimeout))
	waitForScreen(t, master, output, "New workspace", time.Now().Add(ptyTimeout))
	if strings.Contains(output.String(), "\x1b[?1049l") {
		t.Fatal("opening management must keep the terminal attached")
	}
	// Navigation remains responsive while management owns the keyboard.
	if _, err := master.WriteString("\x1b[6~\x1b[F"); err != nil {
		t.Fatalf("navigate workspace manager: %v", err)
	}
	if err := syscall.Kill(int(fixture.child.id()), syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	status := waitForExit(t, fixture.child.child, master, output, "workspace manager SIGTERM")
	if !status.Success() {
		t.Fatalf("manager exit: %s", status)
	}
	after := readTermios(t, master)
	if after.Iflag != before.Iflag {
		t.Fatalf("input flags %#x, want %#x", after.Iflag, before.Iflag)
	}
	if after.Oflag != before.Oflag {
		t.Fatalf("output flags %#x, want %#x", after.Oflag, before.Oflag)
	}
	if stableLocalFlags(uint64(after.Lflag)) != stableLocalFlags(uint64(before.Lflag)) {
		t.Fatalf("local flags %#x, want %#x", after.Lflag, before.Lflag)
	}
	text := output.String()
	disableMouseCapture := lastIndex(t, text, mouseCaptureDisable)
	leaveScreen := strings.LastIndex(text, "\x1b[?1049l")
	if leaveScreen < 0 {
		t.Fatalf("restore alternate screen: %q", text)
	}
	if disableMouseCapture >= leaveScreen {
		t.Fatalf("mouse capture was disabled after leaving the alternate screen: %q", text)
	}
}

func TestPendingSessionOpenCanBeCancelledRetriedAndQuitFromARealTerminal(t *testing.T) {
	fixture := spawnDashboardPtyFixture(t, false, true)
	master, output, before := fixture.master, fixture.output, fixture.originalTermios
	// The quit hint can be split by cursor movements during a differential redraw.
	waitForReady(t, fixture.child.child, master, output, "quits.")
	// A session still connecting is no Activity event, so the dashboard opens
	// on the session itself and Escape cancels its attach.
	waitForScreen(t, master, output, "Esc cancels", time.Now().Add(ptyTimeout))
	if _, err := master.WriteString("\x1b"); err != nil {
		t.Fatalf("cancel opening: %v", err)
	}
	output.clear()
	waitForScreen(t, master, output,
		// A differential renderer writes only changed cells; the preceding
		// words share cells with the opening notice, but this new suffix is
		// written together.
		"retry.", time.Now().Add(ptyTimeout))
	// A background tick must not restart the cancelled request.
	time.Sleep(1100 * time.Millisecond)
	drain(t, master, output)
	if !(expectedOutput{kind: hidden, marker: "quits."}).matches(output) {
		t.Fatal("a background tick restarted the cancelled request")
	}
	output.clear()
	if _, err := master.WriteString("\r"); err != nil {
		t.Fatalf("retry opening: %v", err)
	}
	waitForScreen(t, master, output, "quits.", time.Now().Add(ptyTimeout))
	if _, err := master.WriteString(quitKey); err != nil {
		t.Fatalf("quit while opening: %v", err)
	}
	status := waitForExit(t, fixture.child.child, master, output, "quit during session opening")
	if !status.Success() {
		t.Fatalf("PTY child exit: %s", status)
	}
	if got, want := stableLocalFlags(uint64(readTermios(t, master).Lflag)), stableLocalFlags(uint64(before.Lflag)); got != want {
		t.Fatalf("local flags %#x, want %#x", got, want)
	}
}

// panicFailer turns a helper's failure into a panic the test can read, as
// Rust's helpers panic.
type panicFailer struct{}

func (panicFailer) Helper() {}
func (panicFailer) Fatalf(format string, args ...any) {
	panic(fmt.Sprintf(format, args...))
}

func TestStartupWaitReportsAChildExitWithoutWaitingForTheDeadline(t *testing.T) {
	pair, err := syscall.Socketpair(syscall.AF_UNIX, syscall.SOCK_STREAM, 0)
	if err != nil {
		t.Fatalf("create startup output stream: %v", err)
	}
	if err := syscall.SetNonblock(pair[0], true); err != nil {
		t.Fatal(err)
	}
	master := os.NewFile(uintptr(pair[0]), "startup-output")
	writer := os.NewFile(uintptr(pair[1]), "startup-writer")
	reader := startPtyReader(master)
	t.Cleanup(func() { reader.close(master); _ = master.Close(); _ = writer.Close() })
	failing := startReapChild(t, exec.Command("/bin/sh", "-c", "exit 23"))
	t.Cleanup(failing.kill)
	started := time.Now()
	var failure any
	func() {
		defer func() { failure = recover() }()
		waitForReady(panicFailer{}, failing.child, master, newPtyOutput(), readyMarker)
	}()
	if failure == nil {
		t.Fatal("startup must report child failure")
	}
	message, ok := failure.(string)
	if !ok {
		t.Fatalf("panic diagnostic is %T", failure)
	}
	if !strings.Contains(message, "exited during startup") || !strings.Contains(message, "23") {
		t.Fatal(message)
	}
	if time.Since(started) >= ptyTimeout {
		t.Fatal("startup failure waited for its deadline")
	}
}

func TestFirstStartupDiscoversBothAgentsAndRemainsUsableDuringBackgroundChecks(t *testing.T) {
	fixture := spawnDashboardPtyWithSetup(t, false, false, false, nil, setupFirstRun)
	root := fixture.storage.path()
	// Declared after the fixture so that it drops first: the held check
	// must finish before teardown, even when this fails.
	heldCheck := releaseOnDrop(t, filepath.Join(root, firstRunCheckRelease))
	output := fixture.takeOutput()
	waitForReady(t, fixture.child.child, fixture.master, output, "Welcome to Mjolnir")
	// The held authentication check runs in the background while the welcome
	// is open. Wait for its marker before dismissing the welcome.
	checkStarted := filepath.Join(root, firstRunCheckStarted)
	deadline := time.Now().Add(startupTimeout)
	for !exists(checkStarted) && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if !exists(checkStarted) {
		t.Fatal("first-run authentication check did not start")
	}
	if _, err := fixture.master.WriteString("\r"); err != nil {
		t.Fatal(err)
	}
	waitForOutputUntil(t, fixture.master, output, expectedOutput{kind: hidden, marker: "Welcome to Mjolnir"}, time.Now().Add(ptyTimeout), nil)
	heldCheck()
	// Results that arrive after dismissal become failure notices. They land
	// together, so the bar can say "N failures · latest: …" and cut the
	// latest one short to point to Recent messages; how many fail depends on
	// the host. Match only the start of the check's name.
	waitForScreen(t, fixture.master, output, "Docker image for target", time.Now().Add(startupTimeout))
	config, err := core.ConfigLoadFrom(filepath.Join(root, "config/hel/config.toml"))
	if err != nil {
		t.Fatal(err)
	}
	if len(config.Profiles) != 2 {
		t.Fatalf("%d profiles", len(config.Profiles))
	}
	if got := config.Profiles["codex"].Home; got != filepath.Join(root, ".codex") {
		t.Fatalf("codex home = %q", got)
	}
	if got := config.Profiles["claude"].Home; got != filepath.Join(root, ".claude") {
		t.Fatalf("claude home = %q", got)
	}
	setupState, err := os.ReadFile(filepath.Join(root, "data/hel/setup-state"))
	if err != nil {
		t.Fatal(err)
	}
	if string(setupState) != "complete\n" {
		t.Fatalf("setup state = %q", setupState)
	}
	state, err := store.LoadStateFrom(filepath.Join(root, "data/hel/mj.sqlite3"))
	if err != nil {
		t.Fatal(err)
	}
	if state.Sessions.Len() != 0 {
		t.Fatal("setup created a session")
	}
	// The creation wizard uses the profiles the daemon feed has published,
	// and the daemon reads the saved configuration on its own schedule.
	// The Profiles pane lists their provider once the feed has the profiles.
	// Credentials are intentionally absent here, so profiles themselves show
	// as unavailable rather than by id.
	waitForScreen(t, fixture.master, output, "ANTHROPIC", time.Now().Add(startupTimeout))
	if _, err := fixture.master.WriteString(newSessionKey); err != nil {
		t.Fatal(err)
	}
	waitForScreen(t, fixture.master, output, "New session", time.Now().Add(ptyTimeout))
	if _, err := fixture.master.WriteString(quitKey); err != nil {
		t.Fatal(err)
	}
	if !waitForExit(t, fixture.child.child, fixture.master, output, "quit first-run terminal").Success() {
		t.Fatal("the first-run terminal did not exit successfully")
	}
}
