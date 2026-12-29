// Port of mj-harness-install/src/runtime_manifests.rs.
//
// Single owner for embedded runtime download manifests.

package harnessinstall

import (
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

//go:embed assets/mise/runtime.json
var miseRuntimeJSON []byte

type MiseArtifact struct {
	Version string `json:"version"`
	URL     string `json:"url"`
	Sha256  string `json:"sha256"`
}

// PinnedMise is the pinned static mise download for a Linux CPU
// architecture (Rust's `std::env::consts::ARCH` spelling: `x86_64`,
// `aarch64`), read from `assets/mise/runtime.json`. The worker installs it
// into containers and the image generator adds it to built images, so both
// use this one reader.
func PinnedMise(arch string) (MiseArtifact, error) {
	return pinnedMise("linux", arch)
}

func pinnedMise(osName, arch string) (MiseArtifact, error) {
	key := osName + "-" + arch
	var manifest map[string]any
	if err := json.Unmarshal(miseRuntimeJSON, &manifest); err != nil {
		return MiseArtifact{}, err
	}
	version, _ := manifest["version"].(string)
	if version != core.MiseVersion {
		return MiseArtifact{}, errors.New("mise download metadata does not match the managed runtime pin")
	}
	platforms, _ := manifest["platforms"].(map[string]any)
	platform, _ := platforms[key].(map[string]any)
	field := func(name string) (string, error) {
		if value, ok := platform[name].(string); ok {
			return value, nil
		}
		return "", fmt.Errorf("mise has no pinned %s for %s", name, key)
	}
	sha, err := field("sha256")
	if err != nil {
		return MiseArtifact{}, err
	}
	if err := ValidateSHA256(sha); err != nil {
		return MiseArtifact{}, err
	}
	url, err := field("url")
	if err != nil {
		return MiseArtifact{}, err
	}
	return MiseArtifact{Version: version, URL: url, Sha256: sha}, nil
}

// runtimeManifest is the embedded download manifest of kind, checked against
// its pin and for well-formed digests.
func runtimeManifest(kind string) (any, error) {
	var (
		text           []byte
		version, field string
	)
	switch kind {
	case "node":
		text, version, field = nodeRuntimeJSON, core.NodeVersion, "version"
	case "kimi":
		text, version, field = kimiRuntimeJSON, core.KimiVersion, "version"
	case "grok":
		text, version, field = grokRuntimeJSON, core.GrokVersion, "version"
	case "muse":
		text, version, field = museRuntimeJSON, core.MuseVersion, "muse_version"
	case "opencode":
		text, version, field = opencodeRuntimeJSON, core.OpencodeVersion, "version"
	case "antigravity":
		text, version, field = antigravityRuntimeJSON, core.AntigravityVersion, "version"
	case "vibe":
		text, version, field = vibeRuntimeJSON, core.VibeVersion, "version"
	case "copilot":
		text, version, field = copilotRuntimeJSON, core.CopilotVersion, "version"
	default:
		return nil, fmt.Errorf("unknown runtime manifest %s", kind)
	}
	var value any
	if err := json.Unmarshal(text, &value); err != nil {
		return nil, err
	}
	if !harnessMetadataString(value, field, version) {
		return nil, fmt.Errorf("%s manifest version does not match pin", kind)
	}
	object, _ := value.(map[string]any)
	platforms, _ := object["platforms"].(map[string]any)
	for _, platform := range platforms {
		fields, _ := platform.(map[string]any)
		for key, digest := range fields {
			if strings.HasSuffix(key, "sha256") {
				text, _ := digest.(string)
				if err := ValidateSHA256(text); err != nil {
					return nil, err
				}
			}
		}
	}
	return value, nil
}

// ValidateSHA256 refuses anything but 64 hexadecimal digits.
func ValidateSHA256(value string) error {
	if len(value) != 64 {
		return errors.New("invalid runtime SHA256")
	}
	for i := 0; i < len(value); i++ {
		c := value[i]
		if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f' || c >= 'A' && c <= 'F') {
			return errors.New("invalid runtime SHA256")
		}
	}
	return nil
}

// PlatformArch is the CPU architecture of an image platform.
func PlatformArch(platform string) (string, error) {
	switch platform {
	case "linux/amd64":
		return "x86_64", nil
	case "linux/arm64":
		return "aarch64", nil
	}
	return "", fmt.Errorf("unsupported image platform %s", platform)
}

// RuntimeArtifact is one pinned runtime download for one platform.
type RuntimeArtifact struct {
	URL      string
	Sha256   string
	Target   string
	Filename string
	// Interpreter is the program loader the artifact needs, when the
	// manifest names one.
	Interpreter *string
}

func runtimeArtifact(kind, key string) (RuntimeArtifact, error) {
	metadata, err := runtimeManifest(kind)
	if err != nil {
		return RuntimeArtifact{}, err
	}
	return runtimeArtifactFromMetadata(kind, metadata, key)
}

func runtimeArtifactFromMetadata(kind string, metadata any, key string) (RuntimeArtifact, error) {
	object, _ := metadata.(map[string]any)
	platforms, _ := object["platforms"].(map[string]any)
	platform, _ := platforms[key].(map[string]any)
	field := func(name string) (string, error) {
		value, ok := platform[name].(string)
		if !ok {
			return "", fmt.Errorf("missing %s %s %s", kind, key, name)
		}
		return value, nil
	}
	var target string
	var err error
	switch kind {
	case "kimi", "copilot", "vibe":
		target, err = field("filename")
	case "muse":
		target, err = field("muse_target")
	case "antigravity":
	default:
		target, err = field("target")
	}
	if err != nil {
		return RuntimeArtifact{}, err
	}
	var filename string
	switch kind {
	case "node":
		extension := "tar.gz"
		if strings.HasPrefix(target, "win-") {
			extension = "zip"
		}
		filename = fmt.Sprintf("node-v%s-%s.%s", core.NodeVersion, target, extension)
	case "kimi", "copilot", "vibe":
		filename = target
	case "grok":
		filename = fmt.Sprintf("grok-%s-%s.zst", core.GrokVersion, target)
	case "muse":
		filename = "muse-" + target
	case "opencode":
		filename = fmt.Sprintf("cli-%s-%s.tgz", target, core.OpencodeVersion)
	case "antigravity":
		url, err := field("url")
		if err != nil {
			return RuntimeArtifact{}, err
		}
		filename = url[strings.LastIndexByte(url, '/')+1:]
	default:
		return RuntimeArtifact{}, fmt.Errorf("unknown runtime %s", kind)
	}
	var url string
	switch kind {
	case "node":
		url = fmt.Sprintf("%s/v%s/%s", NodeDistURL, core.NodeVersion, filename)
	case "kimi":
		url = fmt.Sprintf("%s/%s/%s", KimiPrimaryBase, core.KimiVersion, filename)
	case "grok":
		url = fmt.Sprintf("https://storage.googleapis.com/grok-build-public-artifacts/cli/grok-%s-%s.zst", core.GrokVersion, target)
	case "vibe":
		url = fmt.Sprintf("https://github.com/mistralai/mistral-vibe/releases/download/v%s/%s", core.VibeVersion, filename)
	case "copilot":
		url = fmt.Sprintf("https://github.com/github/copilot-cli/releases/download/v%s/%s", core.CopilotVersion, filename)
	case "muse":
		url = fmt.Sprintf("https://lookaside.facebook.com/lookaside/muse/download/?channel=muse&version=%s&file=muse-%s", core.MuseVersion, target)
	case "opencode":
		url = fmt.Sprintf("https://registry.npmjs.org/@opencode/cli-%s/-/cli-%s-%s.tgz", target, target, core.OpencodeVersion)
	case "antigravity":
		if url, err = field("url"); err != nil {
			return RuntimeArtifact{}, err
		}
	}
	shaField := "sha256"
	if kind == "muse" {
		shaField = "muse_sha256"
	}
	sha, err := field(shaField)
	if err != nil {
		return RuntimeArtifact{}, err
	}
	if err := ValidateSHA256(sha); err != nil {
		return RuntimeArtifact{}, err
	}
	var interpreter *string
	if text, ok := platform["interpreter"].(string); ok {
		interpreter = &text
	}
	return RuntimeArtifact{URL: url, Target: target, Filename: filename, Sha256: sha, Interpreter: interpreter}, nil
}

const (
	NodeDistURL     = "https://nodejs.org/dist"
	KimiPrimaryBase = "https://code.kimi.com/kimi-code/binaries"
	GrokPrimaryBase = "https://x.ai/cli"
)

func kimiFallbackURL(filename string) string {
	return fmt.Sprintf("https://code.kimi.ai/kimi-code/binaries/%s/%s", core.KimiVersion, filename)
}
