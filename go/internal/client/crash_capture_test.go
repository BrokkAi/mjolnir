package client

import (
	"bytes"
	"encoding/json"
	"errors"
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

func crashHeader(t *testing.T, path string) telemetry.CrashHeader {
	t.Helper()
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

// enabledFile is the registered policy file, "" while capture is off.
func enabledFile(c *crashCapture) string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.enabled
}

func applied(c *crashCapture) bool { return c.current != nil && c.current.applied }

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

// crashFiles is the crash files in dir other than the off file registered
// at start.
func crashFiles(t *testing.T, c *crashCapture, dir string) []string {
	t.Helper()
	files, err := filepath.Glob(filepath.Join(dir, "*.crash"))
	if err != nil {
		t.Fatal(err)
	}
	c.mu.Lock()
	off := c.offPath
	c.mu.Unlock()
	var others []string
	for _, file := range files {
		if file != off {
			others = append(others, file)
		}
	}
	return others
}

// forward is an SSH forward whose HTTP proxy is server.
func forward(server *httptest.Server) *SshLease {
	return &SshLease{httpProxy: &SshHttpProxy{address: netip.MustParseAddrPort(strings.TrimPrefix(server.URL, "http://")), token: "proxy"}}
}

// The policy a daemon start answers on its HTTP API decides capture until
// another start is observed. Only that start's own answer stands for it.
func TestClientCrashPolicyAttempts(t *testing.T) {
	daemon := telemetry.ClientCrashInstanceID("daemon")
	local := telemetry.ClientCrashPolicy{Capture: telemetry.CaptureLocal, InstanceID: daemon}
	off := telemetry.ClientCrashPolicy{Capture: telemetry.CaptureOff, InstanceID: daemon}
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
		waitCapture(t, c, func(c *crashCapture) bool { return applied(c) && c.enabled != "" })
		if h := crashHeader(t, enabledFile(c)); h.Capture != telemetry.CaptureLocal || h.InstanceID != daemon || h.Executable == "" {
			t.Fatalf("header %+v", h)
		}
		if files := crashFiles(t, c, dir); len(files) != 1 {
			t.Fatalf("files %v", files)
		}
		// The applied start is not asked again.
		identifyOverPipe(t, pid, "start-1")
		if n := requests.Load(); n != 1 {
			t.Fatalf("policy requests %d after applying", n)
		}
	})

	t.Run("restarted", func(t *testing.T) {
		c, dir := startTestCapture(t, true)
		answers := make(chan telemetry.ClientCrashPolicy)
		var requests atomic.Int32
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			requests.Add(1)
			answerPolicy(t, w, <-answers)
		}))
		defer server.Close()
		defer close(answers)
		publishAPI(t, server, pid, "start-1")
		identifyOverPipe(t, pid, "start-1")
		answers <- local
		waitCapture(t, c, func(c *crashCapture) bool { return applied(c) && c.enabled != "" })
		first := enabledFile(c)
		// A new daemon start returns capture to off before it is asked,
		// and while its answer is pending.
		publishAPI(t, server, pid, "start-2")
		identifyOverPipe(t, pid, "start-2")
		if enabled := enabledFile(c); enabled != "" {
			t.Fatalf("capture follows the previous start while the new one is asked: %s", enabled)
		}
		if _, err := os.Stat(first); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("previous policy file remains: %v", err)
		}
		answers <- off
		waitCapture(t, c, func(c *crashCapture) bool { return applied(c) && c.current.daemon.instance == "start-2" })
		if enabled := enabledFile(c); enabled != "" || len(crashFiles(t, c, dir)) != 0 {
			t.Fatalf("capture under an off start: %s", enabled)
		}
		// From off back to on with a third start.
		publishAPI(t, server, pid, "start-3")
		identifyOverPipe(t, pid, "start-3")
		answers <- local
		waitCapture(t, c, func(c *crashCapture) bool { return applied(c) && c.enabled != "" })
		if h := crashHeader(t, enabledFile(c)); h.Capture != telemetry.CaptureLocal || len(crashFiles(t, c, dir)) != 1 || requests.Load() != 3 {
			t.Fatalf("header %+v requests %d", h, requests.Load())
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
			answerPolicy(t, w, off)
		}))
		defer stalled.Close()
		defer close(release)
		healthy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { answerPolicy(t, w, local) }))
		defer healthy.Close()
		identity := DaemonIdentity{InstanceID: "start-1"}
		first := forward(stalled)
		observeDaemon(crashEndpoint{identity: identity, ssh: true, lease: first})
		<-entered
		c.mu.Lock()
		stale := c.current
		c.mu.Unlock()
		// The same daemon through the same forward joins the pending attempt.
		observeDaemon(crashEndpoint{identity: identity, ssh: true, lease: first})
		// A new forward to the same daemon replaces it without waiting.
		observeDaemon(crashEndpoint{identity: identity, ssh: true, lease: forward(healthy)})
		waitCapture(t, c, func(c *crashCapture) bool { return applied(c) && c.enabled != "" })
		select {
		case <-cancelled:
		case <-time.After(10 * time.Second):
			t.Fatal("the replaced attempt was not cancelled")
		}
		if len(entered) != 0 {
			t.Fatal("a pending attempt for the same forward was asked again")
		}
		release <- struct{}{}
		// A replaced attempt that completes anyway installs nothing.
		path, f, ok := c.create(off)
		if !ok {
			t.Fatal("create")
		}
		if c.apply(stale, path, f, false) {
			t.Fatal("a replaced attempt applied its answer")
		}
		_ = f.Close()
		_ = os.Remove(path)
		if h := crashHeader(t, enabledFile(c)); h.Capture != telemetry.CaptureLocal {
			t.Fatalf("header %+v", h)
		}
		if files := crashFiles(t, c, dir); len(files) != 1 {
			t.Fatalf("files %v", files)
		}
	})

	t.Run("unanswered", func(t *testing.T) {
		// A forward answers 502 when it cannot reach the daemon; that is
		// not the daemon's answer, so the next Identity asks again. A
		// daemon without the route answers 404, which stands for its start.
		c, _ := startTestCapture(t, true)
		var requests atomic.Int32
		statuses := []int{http.StatusBadGateway, 0}
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if status := statuses[requests.Add(1)-1]; status != 0 {
				w.WriteHeader(status)
				return
			}
			answerPolicy(t, w, local)
		}))
		defer server.Close()
		lease := forward(server)
		identity := DaemonIdentity{InstanceID: "start-1"}
		observeDaemon(crashEndpoint{identity: identity, ssh: true, lease: lease})
		waitCapture(t, c, func(c *crashCapture) bool { return c.current == nil && requests.Load() == 1 })
		observeDaemon(crashEndpoint{identity: identity, ssh: true, lease: lease})
		waitCapture(t, c, func(c *crashCapture) bool { return applied(c) && c.enabled != "" })

		old := httptest.NewServer(http.NotFoundHandler())
		defer old.Close()
		replaced := forward(old)
		observeDaemon(crashEndpoint{identity: DaemonIdentity{InstanceID: "start-2"}, ssh: true, lease: replaced})
		waitCapture(t, c, func(c *crashCapture) bool { return applied(c) && c.current.daemon.instance == "start-2" })
		observeDaemon(crashEndpoint{identity: DaemonIdentity{InstanceID: "start-2"}, ssh: true, lease: replaced})
		if enabled := enabledFile(c); enabled != "" || requests.Load() != 2 {
			t.Fatalf("enabled %q requests %d", enabled, requests.Load())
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
		enabled, offFile := c.enabled, c.off
		c.mu.Unlock()
		if enabled != "" || offFile != nil || requests.Load() != 1 {
			t.Fatalf("enabled %q off %v requests %d", enabled, offFile, requests.Load())
		}
		if files, _ := filepath.Glob(filepath.Join(dir, "*.crash")); len(files) != 0 {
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
		if enabled := enabledFile(c); enabled != "" {
			t.Fatalf("enabled %q", enabled)
		}
		if err := core.CreateOwnerOnlyDirectory(dir); err != nil {
			t.Fatal(err)
		}
		identifyOverPipe(t, pid, "start-1")
		waitCapture(t, c, func(c *crashCapture) bool { return applied(c) && c.enabled != "" })
		if h := crashHeader(t, enabledFile(c)); h.Capture != telemetry.CaptureLocal || requests.Load() != 2 {
			t.Fatalf("header %+v requests %d", h, requests.Load())
		}
	})
}
