//go:build unix

package chat

import (
	"bytes"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// A client killed while the daemon transcribes cannot clean up, so the
// recording must be off the disk before the daemon has the request.
func TestTheRecordingIsOffTheDiskWhileTheDaemonTranscribesIt(t *testing.T) {
	root := t.TempDir()
	temporary := filepath.Join(root, "tmp")
	t.Setenv("TMPDIR", temporary)
	t.Setenv("MJ_DATA_DIR", filepath.Join(root, "data"))
	t.Setenv("MJ_CONFIG_DIR", filepath.Join(root, "config"))
	source, helper := filepath.Join(root, "source.wav"), filepath.Join(root, "helper")
	t.Setenv("MJ_VOICE_WORKER", helper)
	recording := bytes.Repeat([]byte("voice"), 40_000)
	for _, directory := range []string{temporary, filepath.Dir(client.MetadataPath())} {
		if err := os.MkdirAll(directory, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(source, recording, 0o600); err != nil {
		t.Fatal(err)
	}
	script := "#!/bin/sh\nread -r _\ncat '" + source + "' > \"$2\"\n" + `printf '%s\n' '{"event":"result","text":""}'` + "\n"
	if err := os.WriteFile(helper, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}

	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		uploaded, err := io.ReadAll(r.Body)
		if err != nil || !bytes.Equal(uploaded, recording) {
			t.Errorf("the daemon received %d bytes of a %d byte recording: %v", len(uploaded), len(recording), err)
		}
		left, err := os.ReadDir(core.CurrentDataLayout().StagingDir())
		if err != nil || len(left) != 0 {
			t.Errorf("on disk during the transcription: %v, %v", left, err)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"text":"hello"}`)
	}))
	defer api.Close()
	control, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = control.Close() }()
	metadata := client.DaemonMetadata{
		ProtocolVersion: client.ProtocolVersion,
		Pid:             uint32(os.Getpid()),
		Address:         netip.MustParseAddrPort(control.Addr().String()),
		Token:           "token",
		StartedAt:       "now",
		BuildVersion:    "test",
		InstanceID:      "dictation",
		Placement:       client.DaemonPlacement{Kind: client.DaemonPlacementKindHost},
	}
	encoded, err := json.Marshal(metadata)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(client.MetadataPath(), encoded, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := client.WriteAPIEndpoint(&client.APIEndpointMetadata{
		Address:         netip.MustParseAddrPort(strings.TrimPrefix(api.URL, "http://")),
		Token:           "http-token",
		Pid:             metadata.Pid,
		InstanceID:      metadata.InstanceID,
		ProtocolVersion: client.ProtocolVersion,
	}); err != nil {
		t.Fatal(err)
	}
	go func() {
		for {
			stream, err := control.Accept()
			if err != nil {
				return
			}
			request, err := client.ReadFrame[client.RequestEnvelope](stream)
			if err == nil {
				err = client.WriteFrame(stream, client.ResponseEnvelope{
					ProtocolVersion: client.ProtocolVersion,
					RequestID:       request.RequestID,
					Result: client.DaemonOk[client.DaemonReply](client.DaemonReplyIdentity{Identity: client.DaemonIdentity{
						InstanceID: metadata.InstanceID, BuildVersion: metadata.BuildVersion, Placement: metadata.Placement,
					}}),
				})
			}
			if err != nil {
				t.Errorf("answer the client's identity request: %v", err)
			}
			_ = stream.Close()
		}
	}()

	commands := async.NewUnbounded[VoiceCommand]()
	if err := commands.Send(VoiceCommandFinish); err != nil {
		t.Fatal(err)
	}
	text, err := dictationHandoff(t.Context(), "", async.NewUnbounded[VoiceUpdate](), commands)
	if err != nil || text != "hello" {
		t.Fatalf("dictation = %q, %v", text, err)
	}
}

func TestDevelopmentDictationRecordingDirectory(t *testing.T) {
	root := t.TempDir()
	t.Setenv("HOME", root)
	t.Setenv("XDG_DATA_HOME", filepath.Join(root, "data"))
	t.Setenv("MJ_DATA_DIR", "")
	if err := os.Unsetenv("MJ_DATA_DIR"); err != nil {
		t.Fatal(err)
	}
	t.Setenv(core.InstanceEnv, "")
	t.Setenv("TMPDIR", t.TempDir())
	helper := filepath.Join(root, "helper")
	t.Setenv("MJ_VOICE_WORKER", helper)
	script := `#!/bin/sh
read -r _
printf '%s' "$2" > "$2"
echo '{"event":"result","text":""}'
`
	if err := os.WriteFile(helper, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	record := func() string {
		t.Helper()
		commands := async.NewUnbounded[VoiceCommand]()
		if err := commands.Send(VoiceCommandFinish); err != nil {
			t.Fatal(err)
		}
		audio, err := recordDictation(async.NewUnbounded[VoiceUpdate](), commands)
		if err != nil {
			t.Fatal(err)
		}
		return string(audio)
	}

	path := record()
	companion := core.CurrentDataLayout().Root() + "-dev-staging"
	if filepath.Dir(filepath.Dir(filepath.Dir(path))) != companion {
		t.Fatalf("expected recording under %s, got %s", companion, path)
	}
	for _, dir := range []string{filepath.Dir(path), core.CurrentDataLayout().Root()} {
		if _, err := os.Stat(dir); !os.IsNotExist(err) {
			t.Fatalf("expected %s to be absent, got %v", dir, err)
		}
	}

	t.Setenv(core.InstanceEnv, "isolated")
	path = record()
	staging := core.CurrentDataLayout().StagingDir()
	if !strings.HasPrefix(path, staging+string(filepath.Separator)) {
		t.Fatalf("expected recording under %s, got %s", staging, path)
	}
}
