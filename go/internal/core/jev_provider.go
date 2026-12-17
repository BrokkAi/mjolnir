// The provider that answers Jev's questions: the hosted proxy, or one the user
// runs or pays for.

package core

import (
	_ "embed"
	"net/url"
	"strings"

	"github.com/BrokkAi/mjolnir/go/internal/l10n"
)

// JevProvider is who answers the classifier's questions, named by the wire
// format it speaks.
type JevProvider string

const (
	// JevProviderHosted is the hosted proxy, which adds the questions itself
	// and calls Fastino's GLiDE. The default.
	JevProviderHosted JevProvider = "hosted"
	// JevProviderSystemOne is a server that answers TypeSafe's System One
	// format (`POST /v1/systemone`), as Jev, GLiDE, Cloudflare's Clef and
	// OpenRouter do.
	JevProviderSystemOne JevProvider = "systemone"
	// JevProviderOpenAI is OpenAI's Decisions API (`POST /v1/decisions`).
	JevProviderOpenAI JevProvider = "openai"
)

// The Decisions API's address and its only model
// (https://developers.openai.com/api/docs/guides/decisions, 2026-12-17).
const (
	OpenAIDecisionsEndpoint = "https://api.openai.com/v1/decisions"
	OpenAIDecisionsModel    = "gpt-6-luna"
)

// IsOwn reports a provider of the user's own. The zero value is the hosted
// one.
func (p JevProvider) IsOwn() bool { return p == JevProviderSystemOne || p == JevProviderOpenAI }

func (p *JevProvider) UnmarshalText(text []byte) error {
	switch JevProvider(text) {
	case JevProviderHosted, JevProviderSystemOne, JevProviderOpenAI:
		*p = JevProvider(text)
		return nil
	}
	return serdeUnknownVariant(string(text), "hosted", "systemone", "openai")
}

// JevProviderEnvironment carries the user's own provider, a JevProviderLaunch
// in JSON, in a worker's target launch environment.
const JevProviderEnvironment = "MJ_JEV_PROVIDER"

// JevPrivateEnvironment are the launch variables that carry the user's
// classifier keys. The worker consumes them; nothing it starts may see them.
var JevPrivateEnvironment = []string{FastinoKeyEnvironment, JevProviderEnvironment}

// JevProviderLaunch is what a worker needs to call the user's own provider.
type JevProviderLaunch struct {
	Provider JevProvider `json:"provider"`
	Endpoint string      `json:"endpoint"`
	Model    string      `json:"model"`
	// APIKey is empty for a server that takes none.
	APIKey string `json:"api_key,omitempty"`
}

// Active reports whether sessions started now classify turns: Jev is on
// and its provider can be used. A provider that cannot be used turns Jev off
// for the session (ApplyJevSettingsForTarget), so quota recovery, which needs
// the classifier, asks this rather than Enabled alone.
func (j JevConfig) Active() bool {
	if !j.Enabled {
		return false
	}
	_, err := j.ResolveProvider()
	return err == nil
}

// ResolveProvider is the user's own provider, with its key resolved on the
// host. Nil when Jev is off or the hosted provider answers.
func (j JevConfig) ResolveProvider() (*JevProviderLaunch, error) {
	if !j.Enabled || !j.Provider.IsOwn() {
		return nil, nil
	}
	launch := JevProviderLaunch{Provider: j.Provider, Endpoint: strings.TrimSpace(j.Endpoint), Model: strings.TrimSpace(j.Model)}
	if j.APIKey != nil {
		key, err := resolveActive("jev.api_key", j.APIKey)
		if err != nil {
			return nil, err
		}
		if err := JevConfigValidateAPIKey(key); err != nil {
			return nil, err
		}
		launch.APIKey = key
	}
	if j.Provider == JevProviderOpenAI {
		if launch.Endpoint == "" {
			if launch.APIKey == "" {
				return nil, l10n.NewError("OpenAI's Decisions API needs a key: set api_key under [jev], or API key in Settings → Privacy → Jev classifier.")
			}
			launch.Endpoint = OpenAIDecisionsEndpoint
		}
		if launch.Model == "" {
			launch.Model = OpenAIDecisionsModel
		}
	}
	if launch.Endpoint == "" {
		return nil, l10n.NewError("Your own Jev provider needs an address: set endpoint under [jev], or Endpoint in Settings → Privacy → Jev classifier.")
	}
	if err := JevConfigValidateEndpoint(launch.Endpoint); err != nil {
		return nil, err
	}
	if launch.Model == "" {
		return nil, l10n.NewError("Your own Jev provider needs a model name: set model under [jev], or Model in Settings → Privacy → Jev classifier.")
	}
	return &launch, nil
}

// JevConfigValidateEndpoint checks the full URL of a provider's endpoint.
func JevConfigValidateEndpoint(endpoint string) error {
	parsed, err := url.Parse(endpoint)
	if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Host == "" {
		return l10n.NewError("The Jev endpoint must be a full http:// or https:// URL, such as %s.", "http://localhost:8000/v1/systemone")
	}
	if parsed.User != nil {
		return l10n.NewError("The Jev endpoint cannot contain a user name or password. Use the API key instead.")
	}
	return nil
}

// JevConfigValidateAPIKey checks that a key can be sent in a header.
func JevConfigValidateAPIKey(key string) error {
	for i := 0; i < len(key); i++ {
		if key[i] < 0x21 || key[i] > 0x7e {
			return l10n.NewError("A Jev API key must use printable ASCII without spaces.")
		}
	}
	return nil
}

// HandbackQuestions is the frozen question set of the sub-agent handback
// check, and AfkQuestions that of the repeated-question check. The hosted
// proxy bundles the same files.
//
//go:embed data/activity/handback_questions.json
var HandbackQuestions string

//go:embed data/activity/afk_question_glide.json
var AfkQuestions string
