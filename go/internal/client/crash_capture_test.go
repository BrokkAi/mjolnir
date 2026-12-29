package client

import (
	"bytes"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/telemetry"
)

func TestClientCrashCapture(t *testing.T) {
	switch os.Getenv("MJ_TEST_CLI_CRASH") {
	case "1":
		StartCrashCapture(ProcessKindCli)
		go func() { panic("client panic") }()
		select {}
	case "exit":
		StartCrashCapture(ProcessKindCli)
		FinishCrashCapture()
		os.Exit(0)
	}
	t.Setenv("MJ_DATA_DIR", t.TempDir())
	t.Setenv("MJ_CONFIG_DIR", t.TempDir())
	dir := core.CurrentDataLayout().LogsDir()
	if err := core.CreateOwnerOnlyDirectory(dir); err != nil {
		t.Fatal(err)
	}
	// A normal exit leaves no crash file.
	t.Setenv("MJ_TEST_CLI_CRASH", "exit")
	if out, err := core.RunWithInput(exec.Command(os.Args[0], "-test.run=^TestClientCrashCapture$"), nil); err != nil || !out.Status.Success() {
		t.Fatalf("normal exit: %v %s", err, out.Stderr)
	}
	if files, _ := filepath.Glob(filepath.Join(dir, "mj-cli-*.crash")); len(files) != 0 {
		t.Fatalf("normal exit left %v", files)
	}
	t.Setenv("MJ_TEST_CLI_CRASH", "1")
	out, err := core.RunWithInput(exec.Command(os.Args[0], "-test.run=^TestClientCrashCapture$"), nil)
	files, _ := filepath.Glob(filepath.Join(dir, "mj-cli-*.crash"))
	if err != nil || len(files) != 1 {
		t.Fatalf("%v %v %s", err, files, out.Stderr)
	}
	data, err := os.ReadFile(files[0])
	if err != nil {
		t.Fatal(err)
	}
	line, _, _ := strings.Cut(string(data), "\n")
	var h telemetry.CrashHeader
	cat, ok := telemetry.CrashCategory(data)
	id, kind, nonce, valid := parseClientCrash(filepath.Base(files[0]))
	if json.Unmarshal([]byte(strings.TrimPrefix(line, "mj-crash ")), &h) != nil || !valid || int(id.Pid) != out.Status.Pid() || kind != "cli" || h.Process != kind || h.Launch != nonce || h.Capture != "off" || !ok || cat != "panic" {
		t.Fatalf("unexpected crash %s", data)
	}
}

// identifyOverPipe asks a fake daemon for its identity through the real
// control protocol; the daemon closes the connection right after answering.
func identifyOverPipe(t *testing.T, pid uint32, instance string) {
	t.Helper()
	conn, daemon := net.Pipe()
	identity := DaemonIdentity{InstanceID: instance, BuildVersion: ThisBuild().Published(), Placement: DaemonPlacement{Kind: DaemonPlacementKindHost}}
	go func() {
		defer daemon.Close()
		request, err := ReadFrame[RequestEnvelope](daemon)
		if err != nil {
			t.Errorf("read the request: %v", err)
			return
		}
		if err := WriteFrame(daemon, ResponseEnvelope{ProtocolVersion: request.ProtocolVersion, RequestID: request.RequestID, Result: DaemonOk[DaemonReply](DaemonReplyIdentity{Identity: identity})}); err != nil {
			t.Errorf("answer: %v", err)
		}
	}()
	c := NewDaemonClient(DaemonMetadata{ProtocolVersion: ProtocolVersion, Pid: pid, Token: "control", BuildVersion: identity.BuildVersion, InstanceID: instance, Placement: identity.Placement}, conn)
	defer c.Close()
	if _, err := c.Identity(t.Context()); err != nil {
		t.Fatal(err)
	}
}

// publishAPI writes the local daemon's API endpoint for pid and instance.
func publishAPI(t *testing.T, server *httptest.Server, pid uint32, instance string) {
	t.Helper()
	address := netip.MustParseAddrPort(strings.TrimPrefix(server.URL, "http://"))
	if err := WriteAPIEndpoint(&APIEndpointMetadata{Address: address, Token: "api", Pid: pid, InstanceID: instance, ProtocolVersion: ProtocolVersion}); err != nil {
		t.Fatal(err)
	}
}

func answerPolicy(t *testing.T, w http.ResponseWriter, policy telemetry.ClientCrashPolicy) {
	w.Header().Set("Content-Type", "application/json")
	if err := json.NewEncoder(w).Encode(policy); err != nil {
		t.Errorf("answer policy: %v", err)
	}
}

// waitCapture polls until cond holds for the registered capture.
func waitCapture(t *testing.T, c *crashCapture, cond func(*crashCapture) bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		c.mu.Lock()
		ok := cond(c)
		c.mu.Unlock()
		if ok {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("capture never reached the expected state")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func activeHeader(t *testing.T, c *crashCapture) telemetry.CrashHeader {
	t.Helper()
	c.mu.Lock()
	path := c.active
	c.mu.Unlock()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	line, _, _ := strings.Cut(string(data), "\n")
	var h telemetry.CrashHeader
	if err := json.Unmarshal([]byte(strings.TrimPrefix(line, "mj-crash ")), &h); err != nil {
		t.Fatalf("header %q: %v", line, err)
	}
	return h
}

// startTestCapture registers this process's capture in a fresh data
// directory, with or without its logs directory.
func startTestCapture(t *testing.T, logs bool) (*crashCapture, string) {
	t.Helper()
	root := t.TempDir()
	t.Setenv("MJ_DATA_DIR", root)
	t.Setenv("MJ_CONFIG_DIR", t.TempDir())
	t.Setenv("CI", "")
	t.Setenv("DO_NOT_TRACK", "")
	dir := core.CurrentDataLayout().LogsDir()
	if logs {
		if err := core.CreateOwnerOnlyDirectory(dir); err != nil {
			t.Fatal(err)
		}
	}
	StartCrashCapture(ProcessKindCli)
	c := registeredCrash.Load()
	if c == nil || c.dir != dir {
		t.Fatal("no capture registered")
	}
	t.Cleanup(func() {
		FinishCrashCapture()
		registeredCrash.Store(nil)
	})
	return c, dir
}

func crashFiles(t *testing.T, dir string) []string {
	t.Helper()
	files, err := filepath.Glob(filepath.Join(dir, "*.crash"))
	if err != nil {
		t.Fatal(err)
	}
	return files
}

// The policy a daemon answers on its HTTP API decides capture, whatever the
// connection asked for Identity, and only a daemon start or SSH forward not
// asked before starts an attempt.
func TestClientCrashPolicyAttempts(t *testing.T) {
	daemon := telemetry.ClientCrashInstanceID("daemon")
	local := telemetry.ClientCrashPolicy{Capture: telemetry.CaptureLocal, InstanceID: daemon}
	const pid = 4242

	t.Run("identity", func(t *testing.T) {
		const canary = "/private/CANARY/agent.sock"
		t.Setenv("SSH_AUTH_SOCK", canary)
		c, dir := startTestCapture(t, true)
		var requests atomic.Int32
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			requests.Add(1)
			body, err := io.ReadAll(r.Body)
			for name, values := range r.Header {
				for _, value := range values {
					if strings.Contains(value, "CANARY") {
						t.Errorf("header %s carries %q", name, value)
					}
				}
			}
			if err != nil || bytes.Contains(body, []byte("CANARY")) {
				t.Errorf("body %s %v", body, err)
			}
			answerPolicy(t, w, local)
		}))
		defer server.Close()
		publishAPI(t, server, pid, "start-1")
		// A control-protocol command: the daemon closes the connection as
		// soon as it has answered Identity.
		identifyOverPipe(t, pid, "start-1")
		waitCapture(t, c, func(c *crashCapture) bool { return c.settled && c.current == nil })
		if h := activeHeader(t, c); h.Capture != telemetry.CaptureLocal || h.InstanceID != daemon || h.Executable == "" {
			t.Fatalf("header %+v", h)
		}
		// The policy file replaced the header-only one.
		if files := crashFiles(t, dir); len(files) != 1 {
			t.Fatalf("files %v", files)
		}
		identifyOverPipe(t, pid, "start-1")
		if n := requests.Load(); n != 1 {
			t.Fatalf("policy requests %d after settling", n)
		}
	})

	t.Run("superseded", func(t *testing.T) {
		c, dir := startTestCapture(t, true)
		entered, cancelled, release := make(chan struct{}, 4), make(chan struct{}, 1), make(chan struct{})
		stalled := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			// The server notices the client went away only once it has
			// read the body.
			_, _ = io.Copy(io.Discard, r.Body)
			entered <- struct{}{}
			select {
			case <-r.Context().Done():
				cancelled <- struct{}{}
			case <-release:
			}
			<-release
			answerPolicy(t, w, telemetry.ClientCrashPolicy{Capture: telemetry.CaptureOff, InstanceID: daemon})
		}))
		defer stalled.Close()
		defer close(release)
		healthy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { answerPolicy(t, w, local) }))
		defer healthy.Close()
		forward := func(server *httptest.Server) *SshLease {
			return &SshLease{httpProxy: &SshHttpProxy{address: netip.MustParseAddrPort(strings.TrimPrefix(server.URL, "http://")), token: "proxy"}}
		}
		identity := DaemonIdentity{InstanceID: "start-1"}
		first := forward(stalled)
		observeDaemon(crashEndpoint{identity: identity, ssh: true, lease: first})
		<-entered
		// The same daemon through the same forward joins the pending attempt.
		observeDaemon(crashEndpoint{identity: identity, ssh: true, lease: first})
		// A new forward to the same daemon replaces it without waiting.
		observeDaemon(crashEndpoint{identity: identity, ssh: true, lease: forward(healthy)})
		waitCapture(t, c, func(c *crashCapture) bool { return c.settled })
		select {
		case <-cancelled:
		case <-time.After(10 * time.Second):
			t.Fatal("the replaced attempt was not cancelled")
		}
		if len(entered) != 0 {
			t.Fatal("a pending attempt for the same forward was asked again")
		}
		release <- struct{}{}
		waitCapture(t, c, func(c *crashCapture) bool { return c.current == nil })
		if h := activeHeader(t, c); h.Capture != telemetry.CaptureLocal {
			t.Fatalf("header %+v", h)
		}
		if files := crashFiles(t, dir); len(files) != 1 {
			t.Fatalf("files %v", files)
		}
	})

	t.Run("finished", func(t *testing.T) {
		c, dir := startTestCapture(t, true)
		var requests atomic.Int32
		entered, cancelled := make(chan struct{}, 1), make(chan struct{}, 1)
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			requests.Add(1)
			// The server notices the client went away only once it has
			// read the body.
			_, _ = io.Copy(io.Discard, r.Body)
			entered <- struct{}{}
			<-r.Context().Done()
			cancelled <- struct{}{}
			answerPolicy(t, w, local)
		}))
		defer server.Close()
		publishAPI(t, server, pid, "start-1")
		identifyOverPipe(t, pid, "start-1")
		<-entered
		FinishCrashCapture()
		select {
		case <-cancelled:
		case <-time.After(10 * time.Second):
			t.Fatal("finishing did not cancel the attempt")
		}
		waitCapture(t, c, func(c *crashCapture) bool { return c.current == nil })
		identifyOverPipe(t, pid, "start-2")
		c.mu.Lock()
		active, settled := c.active, c.settled
		c.mu.Unlock()
		if active != "" || settled || requests.Load() != 1 {
			t.Fatalf("active %q settled %v requests %d", active, settled, requests.Load())
		}
		if files := crashFiles(t, dir); len(files) != 0 {
			t.Fatalf("files %v", files)
		}
	})

	t.Run("recovered", func(t *testing.T) {
		// No logs directory: neither the first file nor the policy's can
		// be created, and the same daemon is asked again once it can.
		c, dir := startTestCapture(t, false)
		var requests atomic.Int32
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			requests.Add(1)
			answerPolicy(t, w, local)
		}))
		defer server.Close()
		publishAPI(t, server, pid, "start-1")
		identifyOverPipe(t, pid, "start-1")
		waitCapture(t, c, func(c *crashCapture) bool { return c.current == nil && requests.Load() == 1 })
		c.mu.Lock()
		active, settled := c.active, c.settled
		c.mu.Unlock()
		if active != "" || settled {
			t.Fatalf("active %q settled %v", active, settled)
		}
		if err := core.CreateOwnerOnlyDirectory(dir); err != nil {
			t.Fatal(err)
		}
		identifyOverPipe(t, pid, "start-1")
		waitCapture(t, c, func(c *crashCapture) bool { return c.settled && c.current == nil })
		if h := activeHeader(t, c); h.Capture != telemetry.CaptureLocal || requests.Load() != 2 {
			t.Fatalf("header %+v requests %d", h, requests.Load())
		}
	})
}
