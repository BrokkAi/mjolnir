// Who transcribes dictation, and the three ways it is done.
//
// One function, selectTranscriptionBackend, decides. "Can the daemon
// transcribe?" and "transcribe this" both ask it, so a surface is never told
// dictation works and then refused. The order is the one that costs the
// person least: a ChatGPT subscription they already pay for, then an OpenAI
// API key they already configured, then an engine on this machine that needs
// no account at all.

package daemon

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"

	"github.com/BrokkAi/mjolnir/go/internal/anvilclient"
	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/harnessinstall"
)

// transcriptionBackend is what transcribes a recording.
//
//sumtype:decl
type transcriptionBackend interface {
	isTranscriptionBackend()
}

// transcriptionChatGPT is a Codex profile's ChatGPT subscription login.
type transcriptionChatGPT struct{ authPath string }

// transcriptionOpenAIKey is a Codex profile's OpenAI API key. The key is
// never formatted: the type has no String and is logged nowhere.
type transcriptionOpenAIKey struct{ key string }

// transcriptionLocal is the speech engine on the daemon's own machine.
type transcriptionLocal struct{}

// transcriptionNone is a daemon with nothing to transcribe with, and why its
// machine cannot run the local engine.
type transcriptionNone struct{ local error }

func (transcriptionChatGPT) isTranscriptionBackend()   {}
func (transcriptionOpenAIKey) isTranscriptionBackend() {}
func (transcriptionLocal) isTranscriptionBackend()     {}
func (transcriptionNone) isTranscriptionBackend()      {}

// selectTranscriptionBackend picks the backend for a recording made in a
// session of the preferred profile. localEngine reports why this machine
// cannot run the local engine, or nil when it can.
func selectTranscriptionBackend(config *core.Config, preferred string, localEngine func() error) transcriptionBackend {
	profiles := codexProfiles(config, preferred)
	for _, profile := range profiles {
		if path, ok := chatgptLogin(profile); ok {
			return transcriptionChatGPT{authPath: path}
		}
	}
	for _, profile := range profiles {
		if key, ok := openAIAPIKey(profile); ok {
			return transcriptionOpenAIKey{key: key}
		}
	}
	if err := localEngine(); err != nil {
		return transcriptionNone{local: err}
	}
	return transcriptionLocal{}
}

// codexProfiles is the Codex profiles, the session's own first and the rest
// by ID.
func codexProfiles(config *core.Config, preferred string) []core.HarnessProfile {
	var ids []string
	for id, profile := range config.Profiles {
		if profile.Kind == core.HarnessKindCodex {
			ids = append(ids, id)
		}
	}
	slices.SortFunc(ids, func(left, right string) int {
		if leftOther, rightOther := left != preferred, right != preferred; leftOther != rightOther {
			if leftOther {
				return 1
			}
			return -1
		}
		return strings.Compare(left, right)
	})
	profiles := make([]core.HarnessProfile, len(ids))
	for i, id := range ids {
		profiles[i] = config.Profiles[id]
	}
	return profiles
}

// codexLogin reads a Codex profile's login file; nil when it has none or it
// cannot be read, which is logged.
func codexLogin(profile core.HarnessProfile) (string, *anvilclient.AuthDotJSON) {
	path := filepath.Join(profile.Home, profile.Kind.CredentialFileName())
	auth, err := anvilclient.ReadAuthDotJSONAt(path)
	if err != nil {
		slog.Warn("could not inspect Codex dictation credentials", "error", err.Error())
		return path, nil
	}
	return path, auth
}

// chatgptLogin is the profile's login file when it holds complete
// ChatGPT-subscription OAuth tokens.
func chatgptLogin(profile core.HarnessProfile) (string, bool) {
	path, auth := codexLogin(profile)
	if auth == nil || auth.Tokens == nil {
		return "", false
	}
	tokens := auth.Tokens
	complete := strings.TrimSpace(tokens.AccessToken) != "" &&
		strings.TrimSpace(tokens.RefreshToken) != "" &&
		strings.TrimSpace(tokens.AccountID) != ""
	return path, complete
}

// openAIHost is where OpenAI serves its API. A custom provider elsewhere has
// a key for some other service, which must never be sent to OpenAI.
const openAIHost = "api.openai.com"

// openAIAPIKey is the OpenAI API key a Codex profile authenticates with: the
// one a key sign-in wrote into the login file of a profile on the built-in
// OpenAI provider, or the key of a custom provider whose `base_url` is
// OpenAI's own API.
func openAIAPIKey(profile core.HarnessProfile) (string, bool) {
	provider, err := profile.CodexProvider()
	if err != nil {
		slog.Warn("could not inspect a Codex profile's provider for dictation", "error", err.Error())
		return "", false
	}
	if provider == nil || provider.UsesCodexLogin() {
		_, auth := codexLogin(profile)
		if auth == nil || auth.OpenAIAPIKey == nil {
			return "", false
		}
		key := strings.TrimSpace(*auth.OpenAIAPIKey)
		return key, key != ""
	}
	if host, ok := provider.Host(); !ok || host != openAIHost {
		return "", false
	}
	key, ok := profile.CodexProviderAPIKey(core.ProfileOnlySite(core.ThisMachineOS()))
	key = strings.TrimSpace(key)
	return key, ok && key != ""
}

// localSpeechEngine reports why this machine cannot run the local speech
// engine, or nil: it has no build for the platform, or the daemon has nowhere
// to keep it.
func localSpeechEngine() error {
	if _, err := harnessinstall.SpeechRuntimeDownloadBytes(); err != nil {
		return err
	}
	_, _, err := harnessinstall.InstalledSpeechRuntime(speechEnvironment())
	return err
}

// speechEnvironment is the daemon's own environment, where the engine is
// cached and through whose proxy it is downloaded. Windows names the home
// directory in another variable than the cache root is read from.
func speechEnvironment() map[string]string {
	environment := core.LayerEnvironmentForTarget(os.Environ(), core.ThisMachineOS())
	if home, _ := core.LookupEnvironment(environment, "HOME"); home == "" {
		if home, ok := core.UserHome(); ok {
			core.SetEnvironmentForTarget(environment, "HOME", home, core.ThisMachineOS())
		}
	}
	return environment
}

// speechInstaller owns the one installation of the local speech engine this
// daemon has in flight. A transcription that needs the engine starts it or
// joins it; none repeats it. The installation belongs to no request: a person
// who gives up does not take the download from the next one, so it runs
// detached and holds no upgrade admission. A daemon that stops abandons it,
// and the next transcription starts it again (the installer removes what an
// abandoned one left). A failure reaches everyone who waited and is not
// remembered: the next request tries again.
type speechInstaller struct {
	mu      sync.Mutex
	attempt *speechInstallAttempt
	// install replaces the pinned installation in tests.
	install func(ctx context.Context) (harnessinstall.SpeechRuntime, error)
}

type speechInstallAttempt struct {
	done    chan struct{}
	runtime harnessinstall.SpeechRuntime
	err     error
}

func (s *speechInstaller) installing() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.attempt != nil
}

// ensure answers the installed engine, installing it first when it is not
// there. ctx ends only this caller's wait.
func (s *speechInstaller) ensure(ctx context.Context) (harnessinstall.SpeechRuntime, error) {
	run := s.install
	if run == nil {
		environment := speechEnvironment()
		if runtime, installed, err := harnessinstall.InstalledSpeechRuntime(environment); err != nil {
			return harnessinstall.SpeechRuntime{}, err
		} else if installed {
			return runtime, nil
		}
		run = func(ctx context.Context) (harnessinstall.SpeechRuntime, error) {
			return harnessinstall.EnsureSpeechRuntime(ctx, environment)
		}
	}
	s.mu.Lock()
	attempt := s.attempt
	if attempt == nil {
		attempt = &speechInstallAttempt{done: make(chan struct{})}
		s.attempt = attempt
		detached := context.WithoutCancel(ctx)
		goLogged("local speech engine installation", func() {
			// A panic is logged by goLogged; the waiters still get an answer.
			attempt.err = errors.New("the local speech engine installation stopped unexpectedly")
			defer func() {
				s.mu.Lock()
				s.attempt = nil
				s.mu.Unlock()
				close(attempt.done)
			}()
			slog.Info("installing the local speech engine for dictation")
			attempt.runtime, attempt.err = run(detached)
			if attempt.err != nil {
				slog.Warn("could not install the local speech engine", "error", attempt.err.Error())
			}
		})
	}
	s.mu.Unlock()
	select {
	case <-attempt.done:
		return attempt.runtime, attempt.err
	case <-ctx.Done():
		return harnessinstall.SpeechRuntime{}, ctx.Err()
	}
}

// TerminalTranscriptionStatus says what would transcribe a recording now.
// Rust's `TerminalOperations::terminal_transcription_available` answered only
// whether anything would; the server still derives that from this.
func (r *RuntimeState) TerminalTranscriptionStatus(ctx context.Context, preferredProfile string) (client.TranscriptionStatus, error) {
	config := WithConfigOf(r, func(config *core.Config) core.Config { return *config })
	return blockingTask(ctx, "dictation credentials task panicked", func() (client.TranscriptionStatus, error) {
		switch backend := selectTranscriptionBackend(&config, preferredProfile, localSpeechEngine).(type) {
		case transcriptionChatGPT:
			return client.TranscriptionStatus{Backend: client.TranscriptionBackendChatGPT}, nil
		case transcriptionOpenAIKey:
			return client.TranscriptionStatus{Backend: client.TranscriptionBackendOpenAIKey}, nil
		case transcriptionLocal:
			return r.localTranscriptionStatus()
		case transcriptionNone:
			return client.TranscriptionStatus{Backend: client.TranscriptionBackendNone, Reason: noTranscriptionBackend(backend).Error()}, nil
		}
		panic("unreachable: every transcription backend is handled")
	})
}

func (r *RuntimeState) localTranscriptionStatus() (client.TranscriptionStatus, error) {
	status := client.TranscriptionStatus{Backend: client.TranscriptionBackendLocal, LocalEngine: client.LocalSpeechEngineInstalled}
	if _, installed, err := harnessinstall.InstalledSpeechRuntime(speechEnvironment()); err != nil {
		return client.TranscriptionStatus{}, err
	} else if installed {
		return status, nil
	}
	bytes, err := harnessinstall.SpeechRuntimeDownloadBytes()
	if err != nil {
		return client.TranscriptionStatus{}, err
	}
	status.DownloadBytes = bytes
	status.LocalEngine = client.LocalSpeechEngineMissing
	if r.speech.installing() {
		status.LocalEngine = client.LocalSpeechEngineInstalling
	}
	return status, nil
}

func noTranscriptionBackend(backend transcriptionNone) error {
	return fmt.Errorf("voice transcription has nothing to transcribe with: no Codex profile on the daemon is signed in with ChatGPT or holds an OpenAI API key, and %w", backend.local)
}

// Rust: `TerminalOperations::terminal_transcribe_audio`.
func (r *RuntimeState) TerminalTranscribeAudio(ctx context.Context, preferredProfile string, bytesArg []byte) (string, error) {
	config := WithConfigOf(r, func(config *core.Config) core.Config { return *config })
	backend, err := blockingTask(ctx, "dictation credentials task panicked", func() (transcriptionBackend, error) {
		return selectTranscriptionBackend(&config, preferredProfile, localSpeechEngine), nil
	})
	if err != nil {
		return "", err
	}
	var text string
	switch backend := backend.(type) {
	case transcriptionChatGPT:
		text, err = transcribeCapturedAudio(ctx, backend.authPath, bytesArg)
	case transcriptionOpenAIKey:
		text, err = transcribeWithOpenAIKey(ctx, anvilclient.NewOpenAITranscriber(backend.key), bytesArg)
	case transcriptionLocal:
		text, err = r.transcribeLocally(ctx, bytesArg)
	case transcriptionNone:
		return "", noTranscriptionBackend(backend)
	}
	if err != nil {
		return "", fmt.Errorf("daemon transcribe captured audio: %w", err)
	}
	text = strings.TrimSpace(text)
	if text == "" {
		return "", errors.New("daemon transcription returned no text")
	}
	return text, nil
}

// capturedAudioRequest is the request for a recording as every client
// captures it: a WAV file.
func capturedAudioRequest(ctx context.Context, audio []byte) anvilclient.TranscribeRequest {
	request := anvilclient.NewTranscribeRequest(audio, "audio.wav", "audio/wav")
	request.Cancel = ctx
	return request
}

// transcribeCapturedAudio is `anvil_client::codex_client::CodexClient::
// with_auth_path(auth).transcribe(TranscribeRequest::new(bytes, "audio.wav",
// "audio/wav")).text`. ctx cancels the request, as dropping the Rust future
// does.
func transcribeCapturedAudio(ctx context.Context, authPath string, audio []byte) (string, error) {
	response, err := anvilclient.NewCodexClientWithAuthPath(authPath).Transcribe(capturedAudioRequest(ctx, audio))
	if err != nil {
		return "", err
	}
	return response.Text, nil
}

func transcribeWithOpenAIKey(ctx context.Context, transcriber *anvilclient.OpenAITranscriber, audio []byte) (string, error) {
	response, err := transcriber.Transcribe(capturedAudioRequest(ctx, audio))
	if err != nil {
		return "", err
	}
	return response.Text, nil
}

// transcribeLocally runs the engine on this machine, installing it the first
// time. The recording is checked first, so audio the engine cannot read is
// refused before anything is downloaded for it.
func (r *RuntimeState) transcribeLocally(ctx context.Context, audio []byte) (string, error) {
	if err := harnessinstall.CheckSpeechWAV(audio); err != nil {
		return "", err
	}
	runtime, err := r.speech.ensure(ctx)
	if err != nil {
		return "", fmt.Errorf("install the local speech engine: %w", err)
	}
	directory, err := core.CreateSecretStaging()
	if err != nil {
		return "", err
	}
	defer core.RemoveAllLeftover(directory, core.LeftoverSecret)
	recording := filepath.Join(directory, "audio.wav")
	if err := os.WriteFile(recording, audio, 0o600); err != nil {
		return "", err
	}
	return runtime.Transcribe(ctx, recording)
}
