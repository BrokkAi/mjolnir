//go:build linux

// Port of mj-microvm/src/tests.rs.
//
// The vsock protocol between an engine client and the guest agent, over a
// Unix socket pair. The pair is the same byte stream a vsock connection
// gives; only the transport differs.

package microvm

import (
	"archive/tar"
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// microvmRecordingSystem records stop calls instead of powering anything
// off (guest_agent.rs's test_support::RecordingSystem).
type microvmRecordingSystem struct {
	quiesced atomic.Bool
	// powerOffs counts the calls: a stop request makes one, and so does the
	// main command's exit, as the last thing its monitor does.
	powerOffs      atomic.Int32
	dockerdPidfile *string
	dockerdReaped  atomic.Bool
}

func (s *microvmRecordingSystem) Quiesce() {
	if s.dockerdPidfile != nil {
		pid, err := os.ReadFile(*s.dockerdPidfile)
		if err != nil {
			// Rust's unwrap panics only the agent's thread, so the test
			// sees neither dockerd_reaped nor quiesced set; a Go panic
			// would end the whole test binary.
			return
		}
		s.dockerdReaped.Store(!microvmExists(filepath.Join("/proc", strings.TrimSpace(string(pid)))))
	}
	s.quiesced.Store(true)
}

func (s *microvmRecordingSystem) PowerOff() { s.powerOffs.Add(1) }

type microvmHarness struct {
	agent  *MicrovmAgent
	system *microvmRecordingSystem
}

func newMicrovmHarness() *microvmHarness {
	config := microvmDefaultDockerdConfig()
	config.binary = ""
	return newMicrovmHarnessWithDockerd(config, false)
}

func newMicrovmHarnessWithDockerd(config microvmDockerdConfig, checkReaped bool) *microvmHarness {
	system := &microvmRecordingSystem{}
	if checkReaped {
		pidfile := config.pidfile
		system.dockerdPidfile = &pidfile
	}
	return &microvmHarness{
		agent:  newMicrovmAgentWithDockerd(MicrovmDirectSpawner{}, system, config),
		system: system,
	}
}

// microvmSocketPair is Rust's UnixStream::pair.
func microvmSocketPair(t *testing.T) (*net.UnixConn, *net.UnixConn) {
	t.Helper()
	fds, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_STREAM|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		t.Fatal(err)
	}
	connection := func(fd int) *net.UnixConn {
		file := os.NewFile(uintptr(fd), "socketpair")
		defer file.Close()
		conn, err := net.FileConn(file)
		if err != nil {
			t.Fatal(err)
		}
		return conn.(*net.UnixConn)
	}
	return connection(fds[0]), connection(fds[1])
}

// connect is a client connected to a fresh agent connection, and the
// agent's result.
func (h *microvmHarness) connect(t *testing.T) (*net.UnixConn, <-chan error) {
	clientSide, agentSide := microvmSocketPair(t)
	done := make(chan error, 1)
	go func() { done <- h.agent.Serve(MicrovmUnixTransport{UnixConn: agentSide}) }()
	return clientSide, done
}

func (h *microvmHarness) client(t *testing.T) *MicrovmClient {
	stream, _ := h.connect(t)
	client, err := MicrovmHandshake(MicrovmUnixTransport{UnixConn: stream})
	if err != nil {
		t.Fatal(err)
	}
	return client
}

func microvmExecRequest(argv ...string) MicrovmExecRequest {
	return MicrovmExecRequest{Argv: argv}
}

func microvmPattern(length int) []byte {
	data := make([]byte, length)
	for i := range data {
		data[i] = byte(i % 251)
	}
	return data
}

func microvmCode(info MicrovmExitInfo) string {
	describe := func(value *int32) string {
		if value == nil {
			return "None"
		}
		return fmt.Sprintf("Some(%d)", *value)
	}
	return fmt.Sprintf("code %s, signal %s", describe(info.Code), describe(info.Signal))
}

func TestExecMovesMoreThanAPipeBufferInBothDirectionsAtOnce(t *testing.T) {
	// `cat` echoes while it reads, so a client that sent all its input before
	// reading output would deadlock once either 64 KiB pipe filled.
	harness := newMicrovmHarness()
	input := microvmPattern(1 << 20)
	var stdout, stderr bytes.Buffer
	exit, err := harness.client(t).Exec(
		microvmExecRequest("sh", "-c", "cat; head -c 200000 /dev/zero | tr '\\0' x >&2"),
		bytes.NewReader(input),
		&stdout,
		&stderr,
	)
	if err != nil {
		t.Fatal(err)
	}
	if exit.Code == nil || *exit.Code != 0 {
		t.Fatalf("exit: %s", microvmCode(exit))
	}
	if !bytes.Equal(stdout.Bytes(), input) {
		t.Fatalf("stdout differs from the %d byte input", len(input))
	}
	if !bytes.Equal(stderr.Bytes(), bytes.Repeat([]byte{'x'}, 200_000)) {
		t.Fatalf("stderr holds %d bytes, not 200000 x's", stderr.Len())
	}
}

func TestExecSurvivesAProcessThatStopsReadingStdinEarly(t *testing.T) {
	harness := newMicrovmHarness()
	var stdout bytes.Buffer
	exit, err := harness.client(t).Exec(
		microvmExecRequest("head", "-c", "10"),
		bytes.NewReader(microvmPattern(4<<20)),
		&stdout,
		io.Discard,
	)
	if err != nil {
		t.Fatal(err)
	}
	if exit.Code == nil || *exit.Code != 0 {
		t.Fatalf("exit: %s", microvmCode(exit))
	}
	if !bytes.Equal(stdout.Bytes(), microvmPattern(10)) {
		t.Fatalf("stdout = %v", stdout.Bytes())
	}
}

// Hard-won: review: a background descendant that holds the exec's stdin open
// without reading it left the connection thread blocked in a pipe write after
// the exec had finished.
func TestExecEndsWhenADescendantHoldsUnreadStdinOpen(t *testing.T) {
	harness := newMicrovmHarness()
	stream, done := harness.connect(t)
	client, err := MicrovmHandshake(MicrovmUnixTransport{UnixConn: stream})
	if err != nil {
		t.Fatal(err)
	}
	exit, err := client.Exec(
		microvmExecRequest("sh", "-c", "sleep 5 & exit 0"),
		bytes.NewReader(microvmPattern(2<<20)),
		io.Discard,
		io.Discard,
	)
	if err != nil {
		t.Fatal(err)
	}
	if exit.Code == nil || *exit.Code != 0 {
		t.Fatalf("exit: %s", microvmCode(exit))
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

// microvmHeldInput hands out one line, then waits to be released before
// reporting end of input.
type microvmHeldInput struct {
	sentFirst bool
	release   <-chan struct{}
}

func (h *microvmHeldInput) Read(buffer []byte) (int, error) {
	if !h.sentFirst {
		h.sentFirst = true
		return copy(buffer, "hello\n"), nil
	}
	<-h.release
	return 0, io.EOF
}

// microvmReleaseOnOutput releases the input the first time output arrives.
type microvmReleaseOnOutput struct {
	release chan<- struct{}
	seen    []byte
}

func (w *microvmReleaseOnOutput) Write(data []byte) (int, error) {
	w.seen = append(w.seen, data...)
	if w.release != nil {
		w.release <- struct{}{}
		w.release = nil
	}
	return len(data), nil
}

func TestExecInputClosedByTheClientAfterOutputHasStarted(t *testing.T) {
	harness := newMicrovmHarness()
	held := make(chan struct{}, 1)
	stdout := &microvmReleaseOnOutput{release: held}
	exit, err := harness.client(t).Exec(
		microvmExecRequest("sh", "-c", "read line; echo got $line; cat; echo done"),
		&microvmHeldInput{release: held},
		stdout,
		io.Discard,
	)
	if err != nil {
		t.Fatal(err)
	}
	if exit.Code == nil || *exit.Code != 0 {
		t.Fatalf("exit: %s", microvmCode(exit))
	}
	if got := microvmLossy(stdout.seen); got != "got hello\ndone\n" {
		t.Fatalf("stdout = %q", got)
	}
}

func TestExecReportsExitCodesSignalsAndMissingPrograms(t *testing.T) {
	harness := newMicrovmHarness()
	run := func(request MicrovmExecRequest) (MicrovmExitInfo, string) {
		var stderr bytes.Buffer
		exit, err := harness.client(t).Exec(request, nil, io.Discard, &stderr)
		if err != nil {
			t.Fatal(err)
		}
		return exit, microvmLossy(stderr.Bytes())
	}
	exit, _ := run(microvmExecRequest("sh", "-c", "exit 7"))
	if got := fmt.Sprintf("%s, shell %d", microvmCode(exit), exit.ShellStatus()); got != "code Some(7), signal None, shell 7" {
		t.Fatal(got)
	}
	exit, _ = run(microvmExecRequest("sh", "-c", "kill -KILL $$"))
	if got := fmt.Sprintf("%s, shell %d", microvmCode(exit), exit.ShellStatus()); got != "code None, signal Some(9), shell 137" {
		t.Fatal(got)
	}
	// A command that does not start ends as a shell's would: 127 when its
	// program does not exist, 126 when it exists but cannot run.
	scratch := t.TempDir()
	write := func(name string, mode os.FileMode, contents string) string {
		path := filepath.Join(scratch, name)
		if err := os.WriteFile(path, []byte(contents), mode); err != nil {
			t.Fatal(err)
		}
		return path
	}
	notDirectory := write("not-a-directory", 0o644, "")
	badInterpreter := write("bad-interpreter", 0o755, "#!/nonexistent-interpreter\n")
	notExecutable := write("not-executable", 0o644, "#!/bin/sh\n")
	for _, test := range []struct {
		argv   []string
		cwd    string
		status int32
		stderr string
	}{
		{[]string{"definitely-not-a-program"}, "", 127, "not found"},
		{[]string{"/nonexistent-directory/program"}, "", 127, "No such file or directory"},
		// A missing interpreter is a missing program, as core.SpawnChild
		// and dash report it.
		{[]string{badInterpreter}, "", 127, "No such file or directory"},
		{[]string{notExecutable}, "", 126, "Permission denied"},
		{[]string{scratch}, "", 126, "Permission denied"},
		// The program exists; the working directory does not (#3391).
		{[]string{"pwd"}, "/nonexistent-directory", 126, "/nonexistent-directory: No such file or directory"},
		{[]string{"pwd"}, notDirectory, 126, "Not a directory"},
	} {
		request := microvmExecRequest(test.argv...)
		if test.cwd != "" {
			request.Cwd = &test.cwd
		}
		exit, stderr := run(request)
		if exit.Code == nil || *exit.Code != test.status || !strings.Contains(stderr, test.stderr) {
			t.Errorf("%q in %q: %s: %q, want code %d and %q", test.argv, test.cwd, microvmCode(exit), stderr, test.status, test.stderr)
		}
	}
}

func TestDetachedExecAnswersAtOnceAndTheProcessKeepsRunning(t *testing.T) {
	harness := newMicrovmHarness()
	marker := filepath.Join(t.TempDir(), "marker")
	pid, err := harness.client(t).ExecDetached(microvmExecRequest("sh", "-c", fmt.Sprintf("sleep 0.3; touch %s", marker)))
	if err != nil {
		t.Fatal(err)
	}
	if pid == 0 {
		t.Fatal("pid 0")
	}
	if microvmExists(marker) {
		t.Fatal("the marker exists before the detached process could make it")
	}
	for range 100 {
		if microvmExists(marker) {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatal("the detached process never ran")
}

func microvmRawHello(t *testing.T, stream *net.UnixConn, hello MicrovmHello) *MicrovmFrameSender {
	t.Helper()
	sender := NewMicrovmFrameSender(MicrovmUnixTransport{UnixConn: stream})
	if err := sender.SendJSON(MicrovmFrameKindHello, hello); err != nil {
		t.Fatal(err)
	}
	return sender
}

func TestAPeerWithNoCommonProtocolVersionIsRefusedWithAReason(t *testing.T) {
	harness := newMicrovmHarness()
	stream, done := harness.connect(t)
	microvmRawHello(t, stream, MicrovmHello{Version: 0, MinVersion: 0})
	frames := NewMicrovmFrameReader(stream)
	reply, err := frames.Expect("the refusal")
	if err != nil {
		t.Fatal(err)
	}
	if reply.Kind != MicrovmFrameKindError {
		t.Fatalf("kind %s", reply.Kind)
	}
	if !strings.Contains(microvmLossy(reply.Payload), "do not overlap") {
		t.Fatal(microvmLossy(reply.Payload))
	}
	if err := <-done; err == nil {
		t.Fatal("the agent accepted a peer it cannot speak to")
	}
}

func TestANewerPeerIsServedAtTheVersionBothSpeak(t *testing.T) {
	harness := newMicrovmHarness()
	stream, done := harness.connect(t)
	sender := microvmRawHello(t, stream, MicrovmHello{Version: MicrovmProtocolVersion + 5, MinVersion: MicrovmMinProtocolVersion})
	frames := NewMicrovmFrameReader(stream)
	reply, err := frames.Expect("the agent hello")
	if err != nil {
		t.Fatal(err)
	}
	if reply.Kind != MicrovmFrameKindHello {
		t.Fatalf("kind %s", reply.Kind)
	}
	var hello MicrovmHello
	if err := json.Unmarshal(reply.Payload, &hello); err != nil {
		t.Fatal(err)
	}
	if hello.Version != MicrovmProtocolVersion {
		t.Fatalf("version %d", hello.Version)
	}
	if err := sender.SendJSON(MicrovmFrameKindRequest, MicrovmRequestExec{Request: microvmExecRequest("true")}); err != nil {
		t.Fatal(err)
	}
	exit, err := frames.Expect("the exit frame")
	if err != nil {
		t.Fatal(err)
	}
	if exit.Kind != MicrovmFrameKindExit {
		t.Fatalf("kind %s", exit.Kind)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

func microvmReadText(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func microvmMustWrite(t *testing.T, path string, data []byte) {
	t.Helper()
	if err := os.WriteFile(path, data, 0o666); err != nil {
		t.Fatal(err)
	}
}

func microvmMustSymlink(t *testing.T, target, path string) {
	t.Helper()
	if err := os.Symlink(target, path); err != nil {
		t.Fatal(err)
	}
}

func microvmMustMkdirAll(t *testing.T, path string) {
	t.Helper()
	if err := os.MkdirAll(path, 0o777); err != nil {
		t.Fatal(err)
	}
}

func microvmMustChmod(t *testing.T, path string, mode os.FileMode) {
	t.Helper()
	if err := os.Chmod(path, mode); err != nil {
		t.Fatal(err)
	}
}

func microvmMode(t *testing.T, path string) os.FileMode {
	t.Helper()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	return info.Mode().Perm()
}

func microvmLink(t *testing.T, path string) string {
	t.Helper()
	target, err := os.Readlink(path)
	if err != nil {
		t.Fatal(err)
	}
	return target
}

func TestCopyMovesADirectoryInAndOutWithPodmanNaming(t *testing.T) {
	harness := newMicrovmHarness()
	work := t.TempDir()
	source := filepath.Join(work, "tree")
	microvmMustMkdirAll(t, filepath.Join(source, "sub"))
	microvmMustWrite(t, filepath.Join(source, "big.bin"), microvmPattern(300_000))
	microvmMustWrite(t, filepath.Join(source, "sub/a.txt"), []byte("alpha"))
	microvmMustSymlink(t, "sub/a.txt", filepath.Join(source, "link"))

	// Into an existing directory: the tree lands inside it under its own name.
	inbox := filepath.Join(work, "inbox")
	microvmMustMkdirAll(t, inbox)
	if err := harness.client(t).CopyIn(source, inbox, MicrovmCopyModeItem); err != nil {
		t.Fatal(err)
	}
	if got := microvmReadText(t, filepath.Join(inbox, "tree/big.bin")); got != string(microvmPattern(300_000)) {
		t.Fatal("big.bin differs")
	}
	if got := microvmReadText(t, filepath.Join(inbox, "tree/sub/a.txt")); got != "alpha" {
		t.Fatal(got)
	}
	if got := microvmLink(t, filepath.Join(inbox, "tree/link")); got != "sub/a.txt" {
		t.Fatal(got)
	}

	// To a path that does not exist: the destination becomes the tree's name.
	back := filepath.Join(work, "back")
	if err := harness.client(t).CopyOut(filepath.Join(inbox, "tree"), back, nil, MicrovmCopyModeItem); err != nil {
		t.Fatal(err)
	}
	if got := microvmReadText(t, filepath.Join(back, "big.bin")); got != string(microvmPattern(300_000)) {
		t.Fatal("big.bin differs after the copy out")
	}
	if got := microvmReadText(t, filepath.Join(back, "sub/a.txt")); got != "alpha" {
		t.Fatal(got)
	}

	// A missing destination parent is the agent's refusal, relayed to the client.
	err := harness.client(t).CopyIn(source, "/no/such/parent/tree", MicrovmCopyModeItem)
	if err == nil || !strings.Contains(err.Error(), "does not exist") {
		t.Fatalf("%v", err)
	}
}

func TestCopyContentsMergesIntoAnExistingDirectoryAndCreatesAMissingOne(t *testing.T) {
	harness := newMicrovmHarness()
	work := t.TempDir()
	source := filepath.Join(work, "profile")
	microvmMustMkdirAll(t, filepath.Join(source, "nested/deeper"))
	microvmMustWrite(t, filepath.Join(source, ".dotfile"), []byte("dot"))
	microvmMustWrite(t, filepath.Join(source, "nested/deeper/a.txt"), []byte("alpha"))
	microvmMustSymlink(t, "nested/deeper/a.txt", filepath.Join(source, "link"))
	microvmMustChmod(t, source, 0o750)

	// An existing destination keeps its own mode and what it already holds.
	existing := filepath.Join(work, "existing")
	microvmMustMkdirAll(t, existing)
	microvmMustWrite(t, filepath.Join(existing, "kept"), []byte("kept"))
	microvmMustChmod(t, existing, 0o711)
	if err := harness.client(t).CopyIn(source, existing, MicrovmCopyModeContents); err != nil {
		t.Fatal(err)
	}
	if got := microvmReadText(t, filepath.Join(existing, ".dotfile")); got != "dot" {
		t.Fatal(got)
	}
	if got := microvmReadText(t, filepath.Join(existing, "nested/deeper/a.txt")); got != "alpha" {
		t.Fatal(got)
	}
	if got := microvmLink(t, filepath.Join(existing, "link")); got != "nested/deeper/a.txt" {
		t.Fatal(got)
	}
	if got := microvmReadText(t, filepath.Join(existing, "kept")); got != "kept" {
		t.Fatal(got)
	}
	if microvmExists(filepath.Join(existing, "profile")) {
		t.Fatal("the directory itself must not be nested")
	}
	if got := microvmMode(t, existing); got != 0o711 {
		t.Fatalf("mode %o", got)
	}

	// A missing destination is created, with the source directory's mode.
	created := filepath.Join(work, "created")
	if err := harness.client(t).CopyIn(source, created, MicrovmCopyModeContents); err != nil {
		t.Fatal(err)
	}
	if got := microvmReadText(t, filepath.Join(created, ".dotfile")); got != "dot" {
		t.Fatal(got)
	}
	if got := microvmMode(t, created); got != 0o750 {
		t.Fatalf("mode %o", got)
	}

	// Its parent must exist, and a file in its place is refused.
	err := harness.client(t).CopyIn(source, "/no/such/parent/dest", MicrovmCopyModeContents)
	if err == nil || !strings.Contains(err.Error(), "does not exist") {
		t.Fatalf("%v", err)
	}
	file := filepath.Join(work, "file")
	microvmMustWrite(t, file, []byte("x"))
	err = harness.client(t).CopyIn(source, file, MicrovmCopyModeContents)
	if err == nil || !strings.Contains(err.Error(), "not a directory") {
		t.Fatalf("%v", err)
	}

	// Out of the guest: the same form, into a new host directory.
	back := filepath.Join(work, "back")
	if err := harness.client(t).CopyOut(source, back, nil, MicrovmCopyModeContents); err != nil {
		t.Fatal(err)
	}
	if got := microvmReadText(t, filepath.Join(back, "nested/deeper/a.txt")); got != "alpha" {
		t.Fatal(got)
	}

	// The contents form keeps the safety rules: no writing through a symlink.
	outside := filepath.Join(work, "outside")
	microvmMustMkdirAll(t, outside)
	target := filepath.Join(work, "target")
	microvmMustMkdirAll(t, target)
	microvmMustSymlink(t, outside, filepath.Join(target, "out"))
	// `target/out` is a symlink to a directory; the incoming `out/file` must
	// not go through it.
	incoming := filepath.Join(work, "incoming")
	microvmMustMkdirAll(t, filepath.Join(incoming, "out"))
	microvmMustWrite(t, filepath.Join(incoming, "out/file"), []byte("escape"))
	if err := harness.client(t).CopyIn(incoming, target, MicrovmCopyModeContents); err != nil {
		t.Fatal(err)
	}
	if microvmExists(filepath.Join(outside, "file")) {
		t.Fatal("wrote through a destination symlink")
	}
	if got := microvmReadText(t, filepath.Join(target, "out/file")); got != "escape" {
		t.Fatal(got)
	}
}

func TestUnpackingNeverLeavesTheDestinationOrWritesThroughASymlink(t *testing.T) {
	work := t.TempDir()
	destination := filepath.Join(work, "dest")
	microvmMustMkdirAll(t, destination)
	outside := filepath.Join(work, "outside")
	microvmMustMkdirAll(t, outside)

	type entry struct {
		path   string
		kind   byte
		target string
	}
	tarWith := func(entries ...entry) []byte {
		var buffer bytes.Buffer
		builder := tar.NewWriter(&buffer)
		for _, e := range entries {
			// The name goes into the header as it is: a well-behaved writer
			// would refuse "..".
			size := 0
			if e.kind == tar.TypeReg {
				size = 3
			}
			mode := int64(0o644)
			if e.kind == tar.TypeDir {
				mode = 0o755
			}
			header := &tar.Header{Name: e.path, Typeflag: e.kind, Size: int64(size), Mode: mode, Linkname: e.target, Format: tar.FormatGNU}
			if err := builder.WriteHeader(header); err != nil {
				t.Fatal(err)
			}
			if _, err := builder.Write([]byte("abc")[:size]); err != nil {
				t.Fatal(err)
			}
		}
		if err := builder.Close(); err != nil {
			t.Fatal(err)
		}
		return buffer.Bytes()
	}

	traversal := tarWith(entry{"top/../../escaped", tar.TypeReg, ""})
	err := MicrovmTarcopyUnpack(bytes.NewReader(traversal), destination, nil, MicrovmCopyModeItem)
	if err == nil || !strings.Contains(err.Error(), "leaves its destination") {
		t.Fatalf("%v", err)
	}
	if microvmExists(filepath.Join(work, "escaped")) {
		t.Fatal("an entry left its destination")
	}

	throughLink := tarWith(
		entry{"top", tar.TypeDir, ""},
		entry{"top/out", tar.TypeSymlink, outside},
		entry{"top/out/file", tar.TypeReg, ""},
	)
	err = MicrovmTarcopyUnpack(bytes.NewReader(throughLink), destination, nil, MicrovmCopyModeItem)
	if err == nil || !strings.Contains(err.Error(), "not a directory") {
		t.Fatalf("%v", err)
	}
	if microvmExists(filepath.Join(outside, "file")) {
		t.Fatal("wrote through a symlink")
	}

	device := tarWith(entry{"top", tar.TypeChar, ""})
	if err := MicrovmTarcopyUnpack(bytes.NewReader(device), destination, nil, MicrovmCopyModeItem); err == nil {
		t.Fatal("a device entry was unpacked")
	}
}

func TestStopFlushesBeforeItAnswersAndThenPowersOff(t *testing.T) {
	harness := newMicrovmHarness()
	if err := harness.client(t).Stop(); err != nil {
		t.Fatal(err)
	}
	if !harness.system.quiesced.Load() {
		t.Fatal("the agent answered before it quiesced")
	}
	for range 100 {
		if harness.system.powerOffs.Load() == 1 {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("the agent never powered the machine off")
}

func microvmTestDockerdConfig(work string) microvmDockerdConfig {
	config := microvmDefaultDockerdConfig()
	config.socket = filepath.Join(work, "docker.sock")
	config.pidfile = filepath.Join(work, "docker.pid")
	config.logFile = filepath.Join(work, "dockerd.log")
	config.searchPath = work
	return config
}

func microvmExecutableFile(t *testing.T, path string, script string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(script), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, 0o755); err != nil {
		t.Fatal(err)
	}
}

func microvmWaitFor(t *testing.T, ready func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !ready() {
		if !time.Now().Before(deadline) {
			t.Fatal("timed out waiting for the guest")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestStartAndStopWithoutDockerd(t *testing.T) {
	work := t.TempDir()
	config := microvmTestDockerdConfig(work)
	logFile := config.logFile
	harness := newMicrovmHarnessWithDockerd(config, false)
	release := filepath.Join(work, "release")
	start := time.Now()
	if _, err := harness.client(t).Start(MicrovmStartRequest{
		Argv: []string{
			"sh",
			"-c",
			`while [ -d "$1" ] && [ ! -f "$2" ]; do sleep 0.05; done`,
			"main",
			work,
			release,
		},
	}); err != nil {
		t.Fatal(err)
	}
	if err := harness.client(t).Stop(); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(release, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if elapsed := time.Since(start); elapsed >= 5*time.Second {
		t.Fatalf("took %s", elapsed)
	}
	if microvmExists(logFile) {
		t.Fatal("the dockerd log was opened without a dockerd")
	}
	if !harness.system.quiesced.Load() {
		t.Fatal("the agent never quiesced")
	}
	// The stop request, then the main command's exit: its monitor must not
	// outlive the test.
	microvmWaitFor(t, func() bool { return harness.system.powerOffs.Load() == 2 })
}

func TestDockerdListensBeforeMainAndExitsBeforeQuiesce(t *testing.T) {
	for _, stopRequested := range []bool{false, true} {
		// Rust's tempdir_in("/tmp"): the socket path must fit sun_path.
		work, err := os.MkdirTemp("/tmp", "")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.RemoveAll(work) })
		sbin := filepath.Join(work, "sbin")
		if err := os.Mkdir(sbin, 0o777); err != nil {
			t.Fatal(err)
		}
		config := microvmTestDockerdConfig(work)
		config.searchPath = sbin
		microvmExecutableFile(t, filepath.Join(sbin, "dockerd"), `#!/usr/bin/env python3
import os
import signal
import socket
import sys
import time
from pathlib import Path

args = sys.argv[1:]
pidfile = Path(args[args.index("--pidfile") + 1])
def stop(signum, frame):
    pidfile.with_name("sigterm").touch()
    time.sleep(0.1)
    sys.exit(0)

signal.signal(signal.SIGTERM, stop)
pidfile.write_text(str(os.getpid()))
pidfile.with_name("args").write_text("\n".join(args))
server = socket.socket(socket.AF_UNIX, socket.SOCK_STREAM)
# If start merely checks that the socket file exists, main will get refused.
server.bind(args[args.index("--host") + 1].removeprefix("unix://"))
time.sleep(0.1)
server.listen()
while pidfile.parent.is_dir():
    time.sleep(0.05)
`)
		socket := config.socket
		pidfile := config.pidfile
		harness := newMicrovmHarnessWithDockerd(config, true)
		ready := filepath.Join(work, "main-connected")
		release := filepath.Join(work, "release")
		uid := os.Geteuid()
		gid := 12345
		if _, err := harness.client(t).Start(MicrovmStartRequest{
			Argv: []string{
				"python3",
				"-c",
				`
import socket
import sys
import time
from pathlib import Path

with socket.socket(socket.AF_UNIX, socket.SOCK_STREAM) as client:
    client.connect(sys.argv[1])
ready, release = map(Path, sys.argv[2:])
ready.touch()
while ready.exists() and not release.exists():
    time.sleep(0.05)
`,
				socket,
				ready,
				release,
			},
			User: fmt.Sprintf("%d:%d", uid, gid),
		}); err != nil {
			t.Fatal(err)
		}
		microvmWaitFor(t, func() bool { return microvmExists(ready) })
		args, err := os.ReadFile(filepath.Join(work, "args"))
		if err != nil {
			t.Fatal(err)
		}
		want := []string{
			"--exec-opt",
			"native.cgroupdriver=cgroupfs",
			"--host",
			"unix://" + socket,
			"--group",
			fmt.Sprint(gid),
			"--pidfile",
			pidfile,
		}
		// Rust's str::lines.
		got := strings.Split(strings.TrimSuffix(string(args), "\n"), "\n")
		if fmt.Sprintf("%q", got) != fmt.Sprintf("%q", want) {
			t.Fatalf("dockerd arguments: got %q, want %q", got, want)
		}
		powerOffs := int32(1)
		if stopRequested {
			// The main command's monitor powers off as well.
			powerOffs = 2
			if err := harness.client(t).Stop(); err != nil {
				t.Fatal(err)
			}
		}
		if err := os.WriteFile(release, nil, 0o644); err != nil {
			t.Fatal(err)
		}
		microvmWaitFor(t, func() bool { return harness.system.powerOffs.Load() == powerOffs })
		if !microvmExists(filepath.Join(work, "sigterm")) {
			t.Fatal("dockerd never received SIGTERM")
		}
		if !harness.system.dockerdReaped.Load() {
			t.Fatal("dockerd was still running when the guest quiesced")
		}
	}
}

func TestDockerdEarlyExitDoesNotBlockMain(t *testing.T) {
	work := t.TempDir()
	binary := filepath.Join(work, "dockerd")
	config := microvmTestDockerdConfig(work)
	config.binary = binary
	microvmExecutableFile(t, binary, "#!/bin/sh\necho 'dockerd failed' >&2\nexit 1\n")
	logFile := config.logFile
	harness := newMicrovmHarnessWithDockerd(config, false)
	ran := filepath.Join(work, "main-ran")
	start := time.Now()
	if _, err := harness.client(t).Start(MicrovmStartRequest{Argv: []string{"touch", ran}}); err != nil {
		t.Fatal(err)
	}
	if elapsed := time.Since(start); elapsed >= 5*time.Second {
		t.Fatalf("took %s", elapsed)
	}
	microvmWaitFor(t, func() bool { return harness.system.powerOffs.Load() == 1 })
	if !microvmExists(ran) {
		t.Fatal("the main command never ran")
	}
	log, err := os.ReadFile(logFile)
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.TrimSpace(string(log)); got != "dockerd failed" {
		t.Fatalf("dockerd log: %q", got)
	}
}

func TestRenderedInitPreparesTheGuestForDocker(t *testing.T) {
	init := microvmRenderInitScript()
	if !strings.Contains(init, fmt.Sprintf("for m in %s; do", microvmGuestDrivers)) {
		t.Fatal("the init script does not load the guest drivers")
	}
	if strings.Contains(init, "@GUEST_DRIVERS@") {
		t.Fatal("the driver placeholder was left in the init script")
	}
	find := func(needle string) int {
		index := strings.Index(init, needle)
		if index < 0 {
			t.Fatalf("the init script lacks %q", needle)
		}
		return index
	}
	mount := find("mount -t cgroup2 cgroup2 /sys/fs/cgroup")
	moveInit := find("echo 0 > /sys/fs/cgroup/init/cgroup.procs")
	controllers := find(`echo "+$c" > /sys/fs/cgroup/cgroup.subtree_control`)
	if !(mount < moveInit && moveInit < controllers) {
		t.Fatalf("out of order: mount %d, move init %d, controllers %d", mount, moveInit, controllers)
	}
	if !strings.Contains(init, "[ -e /newroot/var/run ] || [ -L /newroot/var/run ] || (mkdir -p /newroot/var && ln -s /run /newroot/var/run)") {
		t.Fatal("the init script does not link /var/run to /run")
	}
}
