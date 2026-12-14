// Tests of the local speech engine's installation against a local server that
// stands in for the release downloads, and a live test of the pinned engine
// itself.
//
// testdata/speech holds two small `.tar.bz2` archives shaped like the pinned
// ones: an engine archive with a top directory, `bin/engine`,
// `lib/libengine.so` and a program the installer must leave behind, and a
// model archive with the three files the engine reads beside a larger one it
// does not. Go's standard library reads bzip2 and cannot write it, so they are
// checked in.

package harnessinstall

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// speechDownloads serves the fixture files and counts what was asked for.
type speechDownloads struct {
	*httptest.Server
	mu       sync.Mutex
	files    map[string][]byte
	requests map[string]int
}

func newSpeechDownloads(t *testing.T, files map[string][]byte) *speechDownloads {
	t.Helper()
	downloads := &speechDownloads{files: files, requests: map[string]int{}}
	downloads.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		downloads.mu.Lock()
		downloads.requests[r.URL.Path]++
		body, found := downloads.files[r.URL.Path]
		downloads.mu.Unlock()
		if !found {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		_, _ = w.Write(body)
	}))
	t.Cleanup(downloads.Close)
	return downloads
}

func (d *speechDownloads) serve(path string, body []byte) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.files[path] = body
}

func (d *speechDownloads) count(path string) int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.requests[path]
}

func speechFixture(t *testing.T, name string) []byte {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("testdata", "speech", name))
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func speechDigest(data []byte) string {
	digest := sha256.Sum256(data)
	return core.LowerHex(digest[:])
}

// A download that does not match its pinned digest installs nothing and
// leaves nothing behind; the next attempt downloads again and succeeds; after
// that the installation is reused without a request; two installers that
// start together download once; and an installation that lost a file is
// installed again.
func TestSpeechRuntimeInstallIsVerifiedAtomicSharedAndRepaired(t *testing.T) {
	engineArchive := speechFixture(t, "fake-engine-1.0-test.tar.bz2")
	modelArchive := speechFixture(t, "fake-model.tar.bz2")
	vad := []byte("the voice-activity model\n")
	downloads := newSpeechDownloads(t, map[string][]byte{
		"/fake-engine-1.0-test.tar.bz2": engineArchive,
		"/fake-model.tar.bz2":           []byte("not the model that was pinned"),
		"/vad.onnx":                     vad,
	})
	manifest := speechManifest{
		EngineVersion: "1.0",
		ModelName:     "fake",
		Model: speechModel{
			speechDownload: speechDownload{URL: downloads.URL + "/fake-model.tar.bz2", Sha256: speechDigest(modelArchive)},
			Encoder:        "fake-model/encoder.int8.onnx",
			Decoder:        "fake-model/decoder.int8.onnx",
			Tokens:         "fake-model/tokens.txt",
		},
		VAD: speechDownload{URL: downloads.URL + "/vad.onnx", Sha256: speechDigest(vad)},
		Platforms: map[string]speechEngine{"test": {
			speechDownload: speechDownload{URL: downloads.URL + "/fake-engine-1.0-test.tar.bz2", Sha256: speechDigest(engineArchive)},
			Program:        "bin/engine",
			Libraries:      []string{"lib/libengine.so"},
		}},
	}
	cache := t.TempDir()
	environment := map[string]string{"XDG_CACHE_HOME": cache}
	root, err := speechRoot(environment)
	if err != nil {
		t.Fatal(err)
	}
	entries := func() []string {
		t.Helper()
		listed, err := os.ReadDir(root)
		if err != nil {
			t.Fatal(err)
		}
		var names []string
		for _, entry := range listed {
			names = append(names, entry.Name())
		}
		return names
	}

	if _, err := manifest.ensure(context.Background(), environment, "unknown"); err == nil || !strings.Contains(err.Error(), "no build for unknown") {
		t.Fatalf("an unsupported platform ended with %v", err)
	}

	_, err = manifest.ensure(context.Background(), environment, "test")
	if err == nil || !strings.Contains(err.Error(), "download the speech model") || !strings.Contains(err.Error(), "checksum mismatch") {
		t.Fatalf("a model that does not match its digest ended with %v", err)
	}
	if names := entries(); len(names) != 1 || names[0] != installLockFile {
		t.Fatalf("a failed installation left %v", names)
	}
	if _, installed, err := manifest.installed(environment, "test"); err != nil || installed {
		t.Fatalf("a failed installation reads as installed (%v, %v)", installed, err)
	}

	downloads.serve("/fake-model.tar.bz2", modelArchive)
	installed, err := manifest.ensure(context.Background(), environment, "test")
	if err != nil {
		t.Fatal(err)
	}
	install := filepath.Join(root, manifest.installID(manifest.Platforms["test"]))
	for path, want := range map[string]string{
		installed.Program: "the engine program\n",
		filepath.Join(install, "lib", "libengine.so"): "the engine library\n",
		installed.Encoder: "the encoder\n",
		installed.Decoder: "the decoder\n",
		installed.Tokens:  "the tokens\n",
		installed.VAD:     string(vad),
		filepath.Join(install, "bin", "another-program"): "",
	} {
		data, err := os.ReadFile(path)
		if want == "" {
			if !os.IsNotExist(err) {
				t.Fatalf("%s was installed though nothing pinned it (%v)", path, err)
			}
			continue
		}
		if err != nil || string(data) != want {
			t.Fatalf("%s = %q, %v; want %q", path, data, err, want)
		}
	}
	if installed.Program != filepath.Join(install, "bin", "engine") {
		t.Fatalf("program = %s", installed.Program)
	}
	if runtime.GOOS != "windows" && !EntrypointIsExecutable(installed.Program) {
		t.Fatal("the engine program is not executable")
	}
	if names := entries(); len(names) != 2 {
		t.Fatalf("the installation left its downloads behind: %v", names)
	}

	before := downloads.count("/fake-engine-1.0-test.tar.bz2") + downloads.count("/fake-model.tar.bz2") + downloads.count("/vad.onnx")
	if again, err := manifest.ensure(context.Background(), environment, "test"); err != nil || again != installed {
		t.Fatalf("the second request ended with %v, %v", again, err)
	}
	after := downloads.count("/fake-engine-1.0-test.tar.bz2") + downloads.count("/fake-model.tar.bz2") + downloads.count("/vad.onnx")
	if after != before {
		t.Fatalf("an installed engine was downloaded again: %d requests", after-before)
	}

	// Two installers that find nothing installed: the lock lets one install
	// and the other use what it published.
	if err := os.RemoveAll(install); err != nil {
		t.Fatal(err)
	}
	var both sync.WaitGroup
	failures := make(chan error, 2)
	for range 2 {
		both.Add(1)
		go func() {
			defer both.Done()
			if _, err := manifest.ensure(context.Background(), environment, "test"); err != nil {
				failures <- err
			}
		}()
	}
	both.Wait()
	close(failures)
	for err := range failures {
		t.Fatal(err)
	}
	if got := downloads.count("/vad.onnx") - 1; got != 1 {
		t.Fatalf("two installers that started together downloaded %d times", got)
	}

	// An installation that lost a file is not one.
	if err := os.Remove(installed.Decoder); err != nil {
		t.Fatal(err)
	}
	if _, complete, err := manifest.installed(environment, "test"); err != nil || complete {
		t.Fatalf("an installation without its decoder reads as installed (%v, %v)", complete, err)
	}
	if _, err := manifest.ensure(context.Background(), environment, "test"); err != nil {
		t.Fatal(err)
	}
	if data, err := os.ReadFile(installed.Decoder); err != nil || string(data) != "the decoder\n" {
		t.Fatalf("the repaired decoder = %q, %v", data, err)
	}
}

// The pinned engine, model and voice-activity detector, downloaded for real
// and run on the recording the model's own release ships with its reference
// text. It needs the network and about 250 MB, so it runs only when asked:
//
//	MJ_TEST_LIVE_SPEECH_ENGINE=1 go test ./internal/harnessinstall -run TestLivePinnedSpeechEngine -count=1 -v
//
// MJ_TEST_LIVE_SPEECH_CACHE names a directory to keep the installation in
// between runs.
func TestLivePinnedSpeechEngineTranscribesTheModelsOwnSample(t *testing.T) {
	if os.Getenv("MJ_TEST_LIVE_SPEECH_ENGINE") != "1" {
		t.Skip("set MJ_TEST_LIVE_SPEECH_ENGINE=1 to download and run the pinned speech engine")
	}
	cache := os.Getenv("MJ_TEST_LIVE_SPEECH_CACHE")
	if cache == "" {
		cache = t.TempDir()
	}
	environment := map[string]string{"XDG_CACHE_HOME": cache}
	for _, name := range []string{"HTTPS_PROXY", "https_proxy", "ALL_PROXY", "all_proxy", "NO_PROXY", "no_proxy"} {
		if value := os.Getenv(name); value != "" {
			environment[name] = value
		}
	}
	manifest, err := pinnedSpeechManifest()
	if err != nil {
		t.Fatal(err)
	}
	installed, err := EnsureSpeechRuntime(context.Background(), environment)
	if err != nil {
		t.Fatal(err)
	}

	// The sample is in the model archive, which the installation does not
	// keep; fetch it again for its `test_wavs/0.wav`.
	scratch := t.TempDir()
	archive := filepath.Join(scratch, "model.tar.bz2")
	if err := downloadVerified(manifest.Model.URL, archive, manifest.Model.Sha256, environment); err != nil {
		t.Fatal(err)
	}
	sample := filepath.Join(scratch, "0.wav")
	top := strings.SplitN(manifest.Model.Encoder, "/", 2)[0]
	if err := extractBzip2Members(context.Background(), archive, map[string]string{top + "/test_wavs/0.wav": sample}); err != nil {
		t.Fatal(err)
	}
	audio, err := os.ReadFile(sample)
	if err != nil {
		t.Fatal(err)
	}
	if err := CheckSpeechWAV(audio); err != nil {
		t.Fatal(err)
	}
	text, err := installed.Transcribe(context.Background(), sample)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("recognized: %s", text)
	// The release's `test_wavs/trans.txt` for this recording, compared without
	// case or punctuation.
	const reference = "after early nightfall the yellow lamps would light up here and there the squalid quarter of the brothels"
	words := strings.Join(regexp.MustCompile(`[a-z']+`).FindAllString(strings.ToLower(text), -1), " ")
	if words != reference {
		t.Fatalf("recognized %q, want %q", words, reference)
	}
}

// A large artifact is bounded by progress, not by how long the whole of it
// takes: a download that trickles in for longer than the stall bound
// completes and verifies, and one whose connection stays open and goes
// silent fails naming the silence, well before a whole-request limit would.
func TestALargeDownloadIsBoundedByProgressNotByItsLength(t *testing.T) {
	previous := artifactStallTimeout
	artifactStallTimeout = 2 * time.Second
	defer func() { artifactStallTimeout = previous }()

	// More than a pipe buffer, sent in pieces 100 ms apart: over three
	// seconds in all, longer than the stall bound, with enough pieces that a
	// loaded runner would have to pause for twenty of them to look silent.
	payload := bytes.Repeat([]byte("0123456789abcdef"), 5*1024) // 80 KiB
	sum := sha256.Sum256(payload)
	digest := hex.EncodeToString(sum[:])
	silent := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		flusher := w.(http.Flusher)
		const totalPieces = 32
		pieces := totalPieces
		if r.URL.Path == "/silent" {
			// The first pieces, then nothing, with the connection held open.
			pieces = 3
		}
		size := len(payload) / totalPieces
		for piece := 0; piece < pieces; piece++ {
			if _, err := w.Write(payload[piece*size : (piece+1)*size]); err != nil {
				return
			}
			flusher.Flush()
			time.Sleep(100 * time.Millisecond)
		}
		if r.URL.Path == "/silent" {
			select {
			case <-r.Context().Done():
			case <-silent:
			}
		}
	}))
	defer server.Close()
	defer close(silent)

	directory := t.TempDir()
	if err := downloadLargeVerifiedAsync(context.Background(), server.URL+"/slow", filepath.Join(directory, "slow"), digest, nil); err != nil {
		t.Fatalf("a download that kept making progress failed: %v", err)
	}
	started := time.Now()
	err := downloadLargeVerifiedAsync(context.Background(), server.URL+"/silent", filepath.Join(directory, "silent"), digest, nil)
	if err == nil || !strings.Contains(err.Error(), "no data for") {
		t.Fatalf("a download that went silent: %v", err)
	}
	if waited := time.Since(started); waited > 10*time.Second {
		t.Fatalf("the silence was reported after %s", waited)
	}
}

func TestSpeechRootKeepsLegacyCacheLocation(t *testing.T) {
	root := t.TempDir()
	local := t.TempDir()
	got, err := speechRoot(map[string]string{"XDG_CACHE_HOME": root, "HOME": t.TempDir(), "LocalAppData": local})
	if err != nil {
		t.Fatal(err)
	}
	if want := filepath.Join(root, "mjolnir", "speech"); got != want {
		t.Fatalf("speech root = %q, want %q", got, want)
	}
}
