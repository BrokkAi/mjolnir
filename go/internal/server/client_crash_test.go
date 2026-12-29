package server

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/telemetry"
)

func panicClientHelper() {
	panic("/private/CANARY\n\ngoroutine 42 [running]:\ngithub.com/BrokkAi/mjolnir/go/internal/server.CANARY()\n\t/private/CANARY.go:1 +0x1")
}

func TestClientCrashHandoff(t *testing.T) {
	const token = "terminal-token"
	if url := os.Getenv("MJ_TEST_CRASH_URL"); url != "" {
		dir := core.CurrentDataLayout().LogsDir()
		if err := core.CreateOwnerOnlyDirectory(dir); err != nil {
			t.Fatal(err)
		}
		client.StartCrashCapture(client.ProcessKindCli)
		// A daemon answers Identity on its control connection; its HTTP
		// API is url. Capture follows the policy the API answers.
		const pid, instance = 4242, "daemon-start"
		address := netip.MustParseAddrPort(strings.TrimPrefix(url, "http://"))
		if err := client.WriteAPIEndpoint(&client.APIEndpointMetadata{Address: address, Token: token, Pid: pid, InstanceID: instance, ProtocolVersion: client.ProtocolVersion}); err != nil {
			t.Fatal(err)
		}
		conn, daemon := net.Pipe()
		identity := client.DaemonIdentity{InstanceID: instance, BuildVersion: client.ThisBuild().Published(), Placement: client.DaemonPlacement{Kind: client.DaemonPlacementKindHost}}
		go func() {
			defer daemon.Close()
			request, err := client.ReadFrame[client.RequestEnvelope](daemon)
			if err == nil {
				err = client.WriteFrame(daemon, client.ResponseEnvelope{ProtocolVersion: request.ProtocolVersion, RequestID: request.RequestID, Result: client.DaemonOk[client.DaemonReply](client.DaemonReplyIdentity{Identity: identity})})
			}
			if err != nil {
				t.Errorf("fake daemon: %v", err)
			}
		}()
		c := client.NewDaemonClient(client.DaemonMetadata{ProtocolVersion: client.ProtocolVersion, Pid: pid, Token: "control", BuildVersion: identity.BuildVersion, InstanceID: instance, Placement: identity.Placement}, conn)
		if _, err := c.Identity(t.Context()); err != nil {
			t.Fatal(err)
		}
		c.Close()
		// Crash once the policy's file has replaced the header-only one.
		for deadline := time.Now().Add(30 * time.Second); ; {
			if time.Now().After(deadline) {
				t.Fatal("capture never followed the daemon's policy")
			}
			files, _ := filepath.Glob(filepath.Join(dir, "*.crash"))
			if len(files) == 1 {
				if data, err := os.ReadFile(files[0]); err == nil && bytes.Contains(data, []byte(`"capture":"local"`)) {
					break
				}
			}
			time.Sleep(5 * time.Millisecond)
		}
		go panicClientHelper()
		select {}
	}
	// The agent socket path is a local path: no request may carry it.
	t.Setenv("SSH_AUTH_SOCK", "/private/CANARY/agent.sock")
	t.Setenv("CI", "")
	t.Setenv("DO_NOT_TRACK", "")
	old := telemetry.StartDecision()
	defer telemetry.SetStartDecision(old)
	daemonA, daemonB := telemetry.ClientCrashInstanceID("a"), telemetry.ClientCrashInstanceID("b")
	telemetry.SetStartDecision(telemetry.Decision{Collect: true, InstanceID: daemonA})
	fixture := apiOptionsWithClientState(t, &FakeBackend{profileBackend: true}, nil, absentPreferencesPath(t), nil)
	fixture.options.SetLoopbackToken(token)
	app := serve(fixture.options)
	var policyRequests atomic.Int32
	policyServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		policyRequests.Add(1)
		checkClientCrashRequest(t, r)
		app.ServeHTTP(w, r)
	}))
	tmp := t.TempDir()
	cmd := exec.Command(os.Args[0], "-test.run=^TestClientCrashHandoff$")
	cmd.Env = append(os.Environ(), "MJ_TEST_CRASH_URL="+policyServer.URL, "MJ_DATA_DIR="+tmp, "MJ_CONFIG_DIR="+tmp)
	out, err := core.RunWithInput(cmd, nil)
	policyServer.Close()
	if err != nil {
		t.Fatal(err)
	}
	if n := policyRequests.Load(); n != 1 {
		t.Fatalf("policy requests %d", n)
	}
	files, err := filepath.Glob(filepath.Join(core.DataLayoutAt(tmp).LogsDir(), "*.crash"))
	// The policy's file replaced the header-only one registered at start.
	if err != nil || len(files) != 1 {
		t.Fatalf("files %v err %v stderr %s", files, err, out.Stderr)
	}
	pattern := regexp.MustCompile(fmt.Sprintf(`^mj-cli-%d-([0-9]+)-([a-f0-9]{32})\.crash$`, out.Status.Pid()))
	var sample []byte
	var name, start, nonce string
	for _, file := range files {
		m := pattern.FindStringSubmatch(filepath.Base(file))
		if m == nil || start != "" && start != m[1] {
			t.Fatalf("unexpected crash name %s", file)
		}
		start = m[1]
		data, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		line, _, ok := bytes.Cut(data, []byte("\n"))
		var h telemetry.CrashHeader
		if !ok || json.Unmarshal(bytes.TrimPrefix(line, []byte("mj-crash ")), &h) != nil || h.Process != "cli" || h.Launch != m[2] {
			t.Fatalf("invalid header %s", line)
		}
		category, crashed := telemetry.CrashCategory(data)
		switch {
		case h.Capture == telemetry.CaptureLocal && h.Executable != "" && h.InstanceID == daemonA && crashed && category == "panic" && sample == nil:
			name, nonce, sample = filepath.Base(file), h.Launch, data
		default:
			t.Fatalf("unexpected capture %s", data)
		}
	}
	if sample == nil {
		t.Fatalf("no local crash: %s", out.Stderr)
	}
	id, err := core.CurrentWorkerIdentity()
	if err != nil {
		t.Fatal(err)
	}
	// "other" and "other-off" are a different daemon, with collection on and
	// off: neither may take or retire daemon A's crash.
	for _, mode := range []string{"local", "off", "veto", "malformed", "old", "unavailable", "alive", "empty", "other", "other-off"} {
		t.Run(mode, func(t *testing.T) {
			root := t.TempDir()
			spool, err := telemetry.OpenSpool(root, "")
			if err != nil {
				t.Fatal(err)
			}
			defer telemetry.StartSpool(t.Context(), spool, telemetry.DestinationLocal)()
			instance := daemonA
			if mode == "other" || mode == "other-off" {
				instance = daemonB
			}
			telemetry.SetStartDecision(telemetry.Decision{Collect: mode != "off" && mode != "other-off" && mode != "unavailable", Unavailable: mode == "unavailable", InstanceID: instance})
			path := filepath.Join(root, name)
			data := sample
			switch mode {
			case "veto":
				t.Setenv("DO_NOT_TRACK", "1")
			case "malformed":
				data = []byte("invalid\npanic: CANARY\n")
			case "alive":
				path = filepath.Join(root, fmt.Sprintf("mj-cli-%d-%d-%s.crash", id.Pid, id.Start, nonce))
			case "empty":
				data = sample[:bytes.IndexByte(sample, '\n')+1]
			}
			if err := os.WriteFile(path, data, 0600); err != nil {
				t.Fatal(err)
			}
			var reports atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if bytes.Contains(checkClientCrashRequest(t, r), []byte("report")) {
					reports.Add(1)
				}
				if mode == "old" {
					http.NotFound(w, r)
					return
				}
				app.ServeHTTP(w, r)
			}))
			defer srv.Close()
			for range 2 {
				client.RunCrashHandoffForTest(root, srv.URL, token)
			}
			want := 0
			if mode == "local" {
				want = 1
			}
			events, _ := filepath.Glob(filepath.Join(telemetry.SpoolPath(root), "local", "*.json"))
			if len(events) != want || int(reports.Load()) != want {
				t.Fatalf("events %v reports %d", events, reports.Load())
			}
			if want == 1 {
				b, err := os.ReadFile(events[0])
				if err != nil || bytes.Contains(b, []byte("CANARY")) || !bytes.Contains(b, []byte("crash cli panic")) || !bytes.Contains(b, []byte("internal/server.panicClientHelper")) || !bytes.Contains(b, []byte("internal/server/client_crash_test.go")) {
					t.Fatalf("event %s %v", b, err)
				}
			}
			_, raw := os.Stat(path)
			_, handled := os.Stat(path + ".handled")
			retire := mode == "local" || mode == "off" || mode == "malformed"
			if (handled == nil) != retire || (raw == nil) != (!retire && mode != "empty") {
				t.Fatalf("raw %v handled %v", raw, handled)
			}
		})
	}
}

// checkClientCrashRequest fails t when a header or the body of r carries the
// canary, and leaves the body readable again.
func checkClientCrashRequest(t *testing.T, r *http.Request) []byte {
	b, err := io.ReadAll(r.Body)
	if err != nil || bytes.Contains(b, []byte("CANARY")) {
		t.Errorf("request %s %v", b, err)
	}
	for name, values := range r.Header {
		for _, value := range values {
			if strings.Contains(value, "CANARY") {
				t.Errorf("header %s carries %q", name, value)
			}
		}
	}
	r.Body = io.NopCloser(bytes.NewReader(b))
	return b
}
