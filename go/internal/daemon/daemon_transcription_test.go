// Who transcribes, decided from real Codex login files and provider
// configuration, and the one shared installation of the local engine.

package daemon

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/harnessinstall"
)

// observedWaitContext reports when ensure has joined an attempt and is waiting.
type observedWaitContext struct {
	context.Context
	once    sync.Once
	waiting chan struct{}
}

func (c *observedWaitContext) Done() <-chan struct{} {
	c.once.Do(func() { close(c.waiting) })
	return c.Context.Done()
}

// codexProfileFixture is a Codex profile home with the given login file and
// `config.toml`, either of which may be absent.
func codexProfileFixture(t *testing.T, login, config string, environment map[string]string) core.HarnessProfile {
	t.Helper()
	home := t.TempDir()
	for name, text := range map[string]string{"auth.json": login, "config.toml": config} {
		if text == "" {
			continue
		}
		if err := os.WriteFile(filepath.Join(home, name), []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	profile := core.NewHarnessProfile(core.HarnessKindCodex, home)
	profile.Environment = core.EnvironmentFromMap(environment)
	return profile
}

func customCodexProvider(baseURL, envKey string) string {
	return "model = \"some-model\"\n" +
		"model_provider = \"custom\"\n" +
		"[model_providers.custom]\n" +
		"base_url = \"" + baseURL + "\"\n" +
		"env_key = \"" + envKey + "\"\n" +
		"wire_api = \"responses\"\n"
}

const (
	chatgptLoginFile = `{"auth_mode":"chatgpt","tokens":{"id_token":"i","access_token":"a","refresh_token":"r","account_id":"acct"}}`
	apiKeyLoginFile  = `{"auth_mode":"apikey","OPENAI_API_KEY":"sk-from-login"}`
)

// A ChatGPT login is used wherever it is, before any API key; an OpenAI API
// key comes from the login file or from a provider that is OpenAI's own API,
// the session's profile first; another service's key is never taken for
// OpenAI's; and the local engine is what remains, when this machine has one.
func TestTranscriptionBackendIsChatGPTThenAnOpenAIKeyThenTheLocalEngine(t *testing.T) {
	localEngine := func() error { return nil }
	noLocalEngine := func() error { return errors.New("the local speech engine has no build for plan9-mips") }
	subscriber := codexProfileFixture(t, chatgptLoginFile, "", nil)
	keyed := codexProfileFixture(t, apiKeyLoginFile, "", nil)
	openAIProvider := codexProfileFixture(t, "", customCodexProvider("https://api.openai.com/v1", "OPENAI_API_KEY"), map[string]string{"OPENAI_API_KEY": "sk-from-environment"})
	otherService := codexProfileFixture(t, "", customCodexProvider("https://api.deepseek.com/v1", "DEEPSEEK_API_KEY"), map[string]string{"DEEPSEEK_API_KEY": "sk-another-service"})
	signedOut := codexProfileFixture(t, "", "", nil)
	claude := core.NewHarnessProfile(core.HarnessKindClaude, t.TempDir())

	for _, check := range []struct {
		name      string
		profiles  map[string]core.HarnessProfile
		preferred string
		want      transcriptionBackend
	}{
		{"a ChatGPT login beats the session's own API key", map[string]core.HarnessProfile{"keyed": keyed, "subscriber": subscriber}, "keyed",
			transcriptionChatGPT{authPath: filepath.Join(subscriber.Home, "auth.json")}},
		{"the session's own key first", map[string]core.HarnessProfile{"keyed": keyed, "provider": openAIProvider}, "provider",
			transcriptionOpenAIKey{key: "sk-from-environment"}},
		{"otherwise the first key by profile ID", map[string]core.HarnessProfile{"keyed": keyed, "provider": openAIProvider}, "elsewhere",
			transcriptionOpenAIKey{key: "sk-from-login"}},
		{"another service's key is not OpenAI's", map[string]core.HarnessProfile{"other": otherService, "signed-out": signedOut, "claude": claude}, "other",
			transcriptionLocal{}},
		{"no profile at all", nil, "", transcriptionLocal{}},
	} {
		config := core.Config{Profiles: check.profiles}
		if got := selectTranscriptionBackend(&config, check.preferred, localEngine); got != check.want {
			t.Fatalf("%s: backend = %#v, want %#v", check.name, got, check.want)
		}
	}

	config := core.Config{Profiles: map[string]core.HarnessProfile{"other": otherService}}
	none, ok := selectTranscriptionBackend(&config, "other", noLocalEngine).(transcriptionNone)
	if !ok {
		t.Fatal("a machine with no login and no local engine has a backend")
	}
	if message := noTranscriptionBackend(none).Error(); !strings.Contains(message, "nothing to transcribe with") || !strings.Contains(message, "no build for plan9-mips") {
		t.Fatal(message)
	}
}

// Requests that need the engine while it is being installed wait for the one
// installation; a request that gives up does not end it; a failure reaches
// every waiter and is not remembered, so the next request installs again.
func TestSpeechInstallerSharesOneInstallationAndTriesAgainAfterAFailure(t *testing.T) {
	var started atomic.Int32
	release := make(chan error)
	installed := harnessinstall.SpeechRuntime{Program: "engine"}
	installer := &speechInstaller{install: func(context.Context) (harnessinstall.SpeechRuntime, error) {
		started.Add(1)
		if err := <-release; err != nil {
			return harnessinstall.SpeechRuntime{}, err
		}
		return installed, nil
	}}
	type outcome struct {
		runtime harnessinstall.SpeechRuntime
		err     error
	}
	wait := func(ctx context.Context) <-chan outcome {
		done := make(chan outcome, 1)
		go func() {
			runtime, err := installer.ensure(ctx)
			done <- outcome{runtime, err}
		}()
		return done
	}
	within := func(done <-chan outcome) outcome {
		t.Helper()
		select {
		case result := <-done:
			return result
		case <-time.After(30 * time.Second):
			t.Fatal("a waiter was not answered")
			return outcome{}
		}
	}

	impatient, giveUp := context.WithCancel(context.Background())
	firstCtx := &observedWaitContext{Context: context.Background(), waiting: make(chan struct{})}
	secondCtx := &observedWaitContext{Context: context.Background(), waiting: make(chan struct{})}
	first, second, third := wait(firstCtx), wait(secondCtx), wait(impatient)
	awaitCondition(t, "the installation to start", func() bool { return started.Load() == 1 && installer.installing() })
	for _, waiting := range []<-chan struct{}{firstCtx.waiting, secondCtx.waiting} {
		select {
		case <-waiting:
		case <-time.After(30 * time.Second):
			t.Fatal("a request did not join the installation")
		}
	}
	giveUp()
	if result := within(third); !errors.Is(result.err, context.Canceled) {
		t.Fatalf("the request that gave up ended with %v", result.err)
	}
	if !installer.installing() || started.Load() != 1 {
		t.Fatal("a request that gave up ended the installation the others wait for")
	}
	release <- errors.New("checksum mismatch")
	for _, done := range []<-chan outcome{first, second} {
		if result := within(done); result.err == nil || !strings.Contains(result.err.Error(), "checksum mismatch") {
			t.Fatalf("a waiter of the failed installation ended with %v", result.err)
		}
	}
	if started.Load() != 1 {
		t.Fatalf("the waiters started %d installations", started.Load())
	}
	awaitCondition(t, "the failed installation to be forgotten", func() bool { return !installer.installing() })

	retry := wait(context.Background())
	awaitCondition(t, "the next request to install again", func() bool { return started.Load() == 2 })
	release <- nil
	if result := within(retry); result.err != nil || result.runtime != installed {
		t.Fatalf("the installation after a failure ended with %v, %v", result.runtime, result.err)
	}
}
