// The local speech-to-text engine: what the daemon transcribes dictation with
// when it has no login that can.
//
// The engine is sherpa-onnx's `sherpa-onnx-vad-with-offline-asr` (Apache-2.0)
// running a multilingual Whisper model (MIT) behind the Silero voice-activity
// detector (MIT), all pinned by digest in assets/speech/runtime.json. Whisper
// decodes at most 30 seconds at a time, so the detector cuts a recording into
// utterances first; that is the program's whole job, and why it is this one of
// the release's programs. Its arguments and its output are read from the
// pinned release's source, so they change with the pin.

package harnessinstall

import (
	"archive/tar"
	"bufio"
	"compress/bzip2"
	"context"
	"crypto/sha256"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

//go:embed assets/speech/runtime.json
var speechRuntimeJSON []byte

// speechDownload is one pinned file to fetch.
type speechDownload struct {
	URL    string `json:"url"`
	Sha256 string `json:"sha256"`
	Bytes  uint64 `json:"bytes"`
}

// speechModel is the model archive and the members of it the engine reads.
type speechModel struct {
	speechDownload
	Encoder string `json:"encoder"`
	Decoder string `json:"decoder"`
	Tokens  string `json:"tokens"`
}

// speechEngine is one platform's engine archive. Program and Libraries are
// paths inside the archive's top directory, and are installed at the same
// relative paths: the program finds its libraries beside or one directory
// away from itself.
type speechEngine struct {
	speechDownload
	Program   string   `json:"program"`
	Libraries []string `json:"libraries"`
}

type speechManifest struct {
	EngineVersion string                  `json:"engine_version"`
	ModelName     string                  `json:"model_name"`
	Model         speechModel             `json:"model"`
	VAD           speechDownload          `json:"vad"`
	Platforms     map[string]speechEngine `json:"platforms"`
}

// SpeechRuntime is an installed local speech engine.
type SpeechRuntime struct {
	Program string
	VAD     string
	Encoder string
	Decoder string
	Tokens  string
}

func pinnedSpeechManifest() (speechManifest, error) {
	var manifest speechManifest
	if err := json.Unmarshal(speechRuntimeJSON, &manifest); err != nil {
		return speechManifest{}, fmt.Errorf("read the pinned speech engine manifest: %w", err)
	}
	downloads := []speechDownload{manifest.Model.speechDownload, manifest.VAD}
	for _, engine := range manifest.Platforms {
		downloads = append(downloads, engine.speechDownload)
	}
	for _, download := range downloads {
		if err := ValidateSHA256(download.Sha256); err != nil {
			return speechManifest{}, err
		}
	}
	return manifest, nil
}

func speechPlatformKey() string {
	return harnessOSName() + "-" + harnessArchName()
}

// engineFor is the engine build for the running platform.
func (m *speechManifest) engineFor(platform string) (speechEngine, error) {
	engine, ok := m.Platforms[platform]
	if !ok {
		return speechEngine{}, fmt.Errorf("the local speech engine has no build for %s", platform)
	}
	return engine, nil
}

// installID names one exact set of pinned files, so changing any digest
// installs beside the previous set instead of over it.
func (m *speechManifest) installID(engine speechEngine) string {
	digest := sha256.Sum256([]byte(engine.Sha256 + m.Model.Sha256 + m.VAD.Sha256))
	return fmt.Sprintf("%s-%s-%s", m.EngineVersion, m.ModelName, core.LowerHex(digest[:6]))
}

// SpeechRuntimeDownloadBytes is how much the local speech engine downloads
// the first time on this platform, or why it cannot run here.
func SpeechRuntimeDownloadBytes() (uint64, error) {
	manifest, err := pinnedSpeechManifest()
	if err != nil {
		return 0, err
	}
	engine, err := manifest.engineFor(speechPlatformKey())
	if err != nil {
		return 0, err
	}
	return engine.Bytes + manifest.Model.Bytes + manifest.VAD.Bytes, nil
}

func speechRoot(environment map[string]string) (string, error) {
	cacheRoot, err := core.ManagedHarnessCacheRoot(environment["XDG_CACHE_HOME"], environment["HOME"])
	if err != nil {
		return "", err
	}
	return filepath.Join(filepath.Dir(cacheRoot), "speech"), nil
}

// runtimeAt is the runtime an install directory holds, and whether every file
// of it is there.
func (m *speechManifest) runtimeAt(install string, engine speechEngine) (SpeechRuntime, bool) {
	installed := SpeechRuntime{
		Program: filepath.Join(install, filepath.FromSlash(engine.Program)),
		VAD:     filepath.Join(install, "vad.onnx"),
		Encoder: filepath.Join(install, "model", "encoder.onnx"),
		Decoder: filepath.Join(install, "model", "decoder.onnx"),
		Tokens:  filepath.Join(install, "model", "tokens.txt"),
	}
	files := []string{installed.Program, installed.VAD, installed.Encoder, installed.Decoder, installed.Tokens}
	for _, library := range engine.Libraries {
		files = append(files, filepath.Join(install, filepath.FromSlash(library)))
	}
	for _, file := range files {
		if info, err := os.Stat(file); err != nil || !info.Mode().IsRegular() {
			return installed, false
		}
	}
	return installed, true
}

// InstalledSpeechRuntime is the local speech engine if it is already
// installed. It downloads nothing.
func InstalledSpeechRuntime(environment map[string]string) (SpeechRuntime, bool, error) {
	manifest, err := pinnedSpeechManifest()
	if err != nil {
		return SpeechRuntime{}, false, err
	}
	return manifest.installed(environment, speechPlatformKey())
}

func (m *speechManifest) installed(environment map[string]string, platform string) (SpeechRuntime, bool, error) {
	engine, err := m.engineFor(platform)
	if err != nil {
		return SpeechRuntime{}, false, err
	}
	root, err := speechRoot(environment)
	if err != nil {
		return SpeechRuntime{}, false, err
	}
	installed, complete := m.runtimeAt(filepath.Join(root, m.installID(engine)), engine)
	return installed, complete, nil
}

// EnsureSpeechRuntime installs the pinned local speech engine and model, or
// returns the installation that is already there. Every download is checked
// against its pinned digest before anything is unpacked, and the installation
// appears under its final name only when it is complete, so a failed or
// interrupted attempt leaves nothing a later one could mistake for it. The
// install lock serializes daemons that share the cache.
func EnsureSpeechRuntime(ctx context.Context, environment map[string]string) (SpeechRuntime, error) {
	manifest, err := pinnedSpeechManifest()
	if err != nil {
		return SpeechRuntime{}, err
	}
	return manifest.ensure(ctx, environment, speechPlatformKey())
}

func (m *speechManifest) ensure(ctx context.Context, environment map[string]string, platform string) (SpeechRuntime, error) {
	// The helpers below stop for a preparation's cancellation; ctx is this
	// installation's.
	ctx = core.WithPreparationCancellation(ctx, ctx)
	engine, err := m.engineFor(platform)
	if err != nil {
		return SpeechRuntime{}, err
	}
	root, err := speechRoot(environment)
	if err != nil {
		return SpeechRuntime{}, err
	}
	if err := os.MkdirAll(root, 0o777); err != nil {
		return SpeechRuntime{}, err
	}
	lockHandle, err := openLock(filepath.Join(root, installLockFile))
	if err != nil {
		return SpeechRuntime{}, err
	}
	lock, err := lockFile(ctx, lockHandle, false, "local speech engine installer")
	if err != nil {
		return SpeechRuntime{}, err
	}
	defer lock.Drop()

	install := filepath.Join(root, m.installID(engine))
	if installed, complete := m.runtimeAt(install, engine); complete {
		return installed, nil
	}
	// Under the lock nothing else is installing: a staging directory here was
	// abandoned by an installer that died, and an incomplete installation
	// lost files after it was published.
	entries, err := os.ReadDir(root)
	if err != nil {
		return SpeechRuntime{}, err
	}
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), ".install-") {
			if err := os.RemoveAll(filepath.Join(root, entry.Name())); err != nil {
				return SpeechRuntime{}, fmt.Errorf("remove an abandoned speech engine download: %w", err)
			}
		}
	}
	if err := os.RemoveAll(install); err != nil {
		return SpeechRuntime{}, fmt.Errorf("remove the incomplete speech engine installation: %w", err)
	}

	staging, err := os.MkdirTemp(root, ".install-")
	if err != nil {
		return SpeechRuntime{}, err
	}
	defer os.RemoveAll(staging)
	staged, _ := m.runtimeAt(staging, engine)
	for _, directory := range []string{filepath.Dir(staged.Encoder), filepath.Dir(staged.Program)} {
		if err := os.MkdirAll(directory, 0o777); err != nil {
			return SpeechRuntime{}, err
		}
	}

	engineArchive := filepath.Join(staging, "engine.tar.bz2")
	if err := downloadLargeVerifiedAsync(ctx, engine.URL, engineArchive, engine.Sha256, environment); err != nil {
		return SpeechRuntime{}, fmt.Errorf("download the speech engine: %w", err)
	}
	top := strings.TrimSuffix(path.Base(engine.URL), ".tar.bz2")
	members := map[string]string{path.Join(top, engine.Program): staged.Program}
	for _, library := range engine.Libraries {
		destination := filepath.Join(staging, filepath.FromSlash(library))
		if err := os.MkdirAll(filepath.Dir(destination), 0o777); err != nil {
			return SpeechRuntime{}, err
		}
		members[path.Join(top, library)] = destination
	}
	if err := extractBzip2Members(ctx, engineArchive, members); err != nil {
		return SpeechRuntime{}, fmt.Errorf("unpack the speech engine: %w", err)
	}
	if err := os.Remove(engineArchive); err != nil {
		return SpeechRuntime{}, err
	}
	if err := os.Chmod(staged.Program, 0o755); err != nil {
		return SpeechRuntime{}, err
	}

	modelArchive := filepath.Join(staging, "model.tar.bz2")
	if err := downloadLargeVerifiedAsync(ctx, m.Model.URL, modelArchive, m.Model.Sha256, environment); err != nil {
		return SpeechRuntime{}, fmt.Errorf("download the speech model: %w", err)
	}
	if err := extractBzip2Members(ctx, modelArchive, map[string]string{
		m.Model.Encoder: staged.Encoder,
		m.Model.Decoder: staged.Decoder,
		m.Model.Tokens:  staged.Tokens,
	}); err != nil {
		return SpeechRuntime{}, fmt.Errorf("unpack the speech model: %w", err)
	}
	if err := os.Remove(modelArchive); err != nil {
		return SpeechRuntime{}, err
	}
	if err := downloadVerifiedAsync(ctx, m.VAD.URL, staged.VAD, m.VAD.Sha256, environment); err != nil {
		return SpeechRuntime{}, fmt.Errorf("download the voice-activity model: %w", err)
	}

	if err := harnessRename(staging, install); err != nil {
		return SpeechRuntime{}, fmt.Errorf("publish the speech engine installation: %w", err)
	}
	installed, complete := m.runtimeAt(install, engine)
	if !complete {
		return SpeechRuntime{}, fmt.Errorf("the speech engine installation at %s is incomplete after it was published", install)
	}
	return installed, nil
}

// cancellableReader fails its reads once ctx ends, so decompressing a large
// archive entry that is being skipped stops with the installation.
type cancellableReader struct {
	ctx   context.Context
	inner io.Reader
}

func (r cancellableReader) Read(buffer []byte) (int, error) {
	if r.ctx.Err() != nil {
		return 0, core.PreparationCancelled{}
	}
	return r.inner.Read(buffer)
}

// extractBzip2Members writes the named regular files of a `.tar.bz2` archive
// to their destinations and fails when the archive lacks one. Destinations
// come from the caller, never from the archive, so an entry cannot choose
// where it lands.
func extractBzip2Members(ctx context.Context, archive string, members map[string]string) error {
	file, err := os.Open(archive)
	if err != nil {
		return fmt.Errorf("open archive %s: %w", archive, err)
	}
	defer file.Close()
	reader := tar.NewReader(bzip2.NewReader(cancellableReader{ctx: ctx, inner: bufio.NewReaderSize(file, 1024*1024)}))
	remaining := len(members)
	found := map[string]bool{}
	for remaining > 0 {
		header, err := reader.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return fmt.Errorf("read archive %s: %w", archive, err)
		}
		for wanted, destination := range members {
			if found[wanted] || !harnessArchivePathEqual(header.Name, wanted) {
				continue
			}
			if !harnessTarIsFile(header) {
				return fmt.Errorf("archive entry %s is not a regular file", wanted)
			}
			if err := harnessUnpackFile(reader, header, destination); err != nil {
				return fmt.Errorf("extract %s to %s: %w", wanted, destination, err)
			}
			found[wanted] = true
			remaining--
		}
	}
	for wanted := range members {
		if !found[wanted] {
			return fmt.Errorf("archive %s did not contain %s", archive, wanted)
		}
	}
	return nil
}

// speechSegment is one line of the engine's standard output: the start and
// end of an utterance in seconds, then its text
// (`fprintf(stdout, "%.3f -- %.3f: ", ...)` in the pinned release).
var speechSegment = regexp.MustCompile(`^\d+\.\d{3} -- \d+\.\d{3}: (.*)$`)

// speechOutputBytes bounds what is kept of the engine's output. It prints its
// configuration and one line per utterance: a recording at the daemon's
// 25 MB upload limit is under fourteen minutes of speech, a few kilobytes of
// text.
const speechOutputBytes = 4 * 1024 * 1024

// Transcribe runs the engine on a 16-bit mono PCM WAV file and returns what
// was said, with the utterances joined by spaces. Silence is the empty
// string. Cancelling ctx stops the engine; it has no deadline of its own,
// because how long a recording takes depends on the machine.
func (r SpeechRuntime) Transcribe(ctx context.Context, wav string) (string, error) {
	command := exec.Command(r.Program,
		"--silero-vad-model="+r.VAD,
		"--whisper-encoder="+r.Encoder,
		"--whisper-decoder="+r.Decoder,
		"--tokens="+r.Tokens,
		"--num-threads="+strconv.Itoa(speechThreads()),
		wav,
	)
	output, err := core.RunBounded(ctx, command, speechOutputBytes, time.Duration(math.MaxInt64))
	if err != nil {
		return "", fmt.Errorf("run the local speech engine: %w", err)
	}
	if output.Status == nil || !output.Status.Success() {
		return "", fmt.Errorf("the local speech engine failed: %s", outputSummary(&output))
	}
	return parseSpeechOutput(output.Stdout)
}

func parseSpeechOutput(stdout []byte) (string, error) {
	var utterances []string
	for _, line := range strings.Split(strings.ToValidUTF8(string(stdout), "�"), "\n") {
		line = strings.TrimRight(line, "\r")
		if strings.TrimSpace(line) == "" {
			continue
		}
		match := speechSegment.FindStringSubmatch(line)
		if match == nil {
			return "", fmt.Errorf("the local speech engine printed a line that is not an utterance: %s", debugString(line))
		}
		if text := strings.TrimSpace(match[1]); text != "" {
			utterances = append(utterances, text)
		}
	}
	return strings.Join(utterances, " "), nil
}

// speechThreads is how many threads the engine decodes with: every processor
// up to four, the most the engine's own examples for this program use. It is
// a throughput setting, and one thread is correct on any machine.
func speechThreads() int {
	return min(max(runtime.NumCPU(), 1), 4)
}

var errSpeechWAV = errors.New("the local speech engine reads 16-bit mono PCM WAV")

// CheckSpeechWAV refuses audio the engine would misread: it takes a RIFF WAVE
// file of 16-bit PCM samples on one channel, at any sample rate (it resamples
// to 16 kHz itself).
func CheckSpeechWAV(audio []byte) error {
	if len(audio) < 12 || string(audio[0:4]) != "RIFF" || string(audio[8:12]) != "WAVE" {
		return fmt.Errorf("%w; this recording is not a WAV file", errSpeechWAV)
	}
	for offset := 12; offset+8 <= len(audio); {
		size := int(uint32(audio[offset+4]) | uint32(audio[offset+5])<<8 | uint32(audio[offset+6])<<16 | uint32(audio[offset+7])<<24)
		body := offset + 8
		if string(audio[offset:offset+4]) == "fmt " {
			if size < 16 || body+16 > len(audio) {
				break
			}
			format := int(audio[body]) | int(audio[body+1])<<8
			channels := int(audio[body+2]) | int(audio[body+3])<<8
			bits := int(audio[body+14]) | int(audio[body+15])<<8
			if format != 1 || channels != 1 || bits != 16 {
				return fmt.Errorf("%w; this recording has format %d, %d channel(s), %d bits", errSpeechWAV, format, channels, bits)
			}
			return nil
		}
		// Chunks are padded to an even length.
		offset = body + size + size%2
	}
	return fmt.Errorf("%w; this recording has no format chunk", errSpeechWAV)
}
