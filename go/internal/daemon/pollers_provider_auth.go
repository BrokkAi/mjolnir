// Port of mj-daemon/src/pollers/provider_auth.rs.

// Provider interpretation is refreshed in background, once per Codex configuration.

package daemon

import (
	"log/slog"
	"maps"
	"reflect"
	"slices"
	"strings"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// One Codex configuration: a home, and the profile overlay layered over it
// (Rust's `(PathBuf, Option<String>)`; a comparable struct, because a pointer
// in a map key would compare by address).
type configSource struct {
	home       string
	hasOverlay bool
	overlay    string
}

func configSourceOf(profile *core.HarnessProfile) configSource {
	source := configSource{home: profile.Home}
	if profile.CodexProfile != nil {
		source.hasOverlay = true
		source.overlay = *profile.CodexProfile
	}
	return source
}

// overlayName is the overlay as the optional name the config readers take.
func (s configSource) overlayName() *string {
	if !s.hasOverlay {
		return nil
	}
	overlay := s.overlay
	return &overlay
}

// compare orders sources as Rust's tuple does: by home, then None before Some.
func (s configSource) compare(other configSource) int {
	if byHome := strings.Compare(s.home, other.home); byHome != 0 {
		return byHome
	}
	if s.hasOverlay != other.hasOverlay {
		if !s.hasOverlay {
			return -1
		}
		return 1
	}
	return strings.Compare(s.overlay, other.overlay)
}

// providerAuthEntry is what the cache holds for one configuration: the files
// as last read, and what they said (nil when they could not be interpreted).
type providerAuthEntry struct {
	files  core.ConfigFiles
	scheme *bool
}

// Rust derives: Clone, Default
type providerAuthCache struct {
	files map[configSource]providerAuthEntry
	// schemes is, per Codex profile, whether the login file sync skips it.
	schemes map[string]bool
	parses  int
}

// Called by the existing 500 ms background configuration refresh. A
// malformed provider is reported and excluded until its contents change.
func (p *providerAuthCache) refresh(config *core.Config) bool {
	if p.files == nil {
		p.files = map[configSource]providerAuthEntry{}
	}
	sourceSet := map[configSource]struct{}{}
	for _, profile := range config.Profiles {
		if profile.Kind == core.HarnessKindCodex {
			sourceSet[configSourceOf(&profile)] = struct{}{}
		}
	}
	sources := make([]configSource, 0, len(sourceSet))
	for source := range sourceSet {
		sources = append(sources, source)
	}
	slices.SortFunc(sources, configSource.compare)
	for cached := range p.files {
		if _, kept := sourceSet[cached]; !kept {
			delete(p.files, cached)
		}
	}
	for _, source := range sources {
		overlay := source.overlayName()
		described := core.DescribeConfig(source.home, overlay)
		files, err := core.ConfigFilesRead(source.home, overlay)
		if err != nil {
			slog.Warn("cannot read credential provider configuration", "error", errorChainText(err), "config", described)
			delete(p.files, source)
			continue
		}
		if previous, found := p.files[source]; found && reflect.DeepEqual(previous.files, files) {
			continue
		}
		// Layering and parsing failures are cached with the files that
		// caused them, so each is reported once per change.
		var scheme *bool
		text, err := files.Layer(source.home)
		switch {
		case err != nil:
			slog.Warn("invalid credential provider configuration", "error", errorChainText(err), "config", described)
		case text != nil:
			p.parses++
			provider, err := core.ParseConfig(*text, described)
			if err != nil {
				slog.Warn("invalid credential provider configuration", "error", err.Error(), "config", described)
			} else {
				skips := provider != nil && provider.SkipsLoginFileSync()
				scheme = &skips
			}
		default:
			none := false
			scheme = &none
		}
		p.files[source] = providerAuthEntry{files: files, scheme: scheme}
	}
	schemes := map[string]bool{}
	for id, profile := range config.Profiles {
		// Only a Codex profile's answer needs its parsed files. Every other
		// profile's reads none and depends on the session's host, so
		// CredentialSyncTargetsFromSources asks for it there.
		if profile.Kind != core.HarnessKindCodex {
			continue
		}
		if entry := p.files[configSourceOf(&profile)]; entry.scheme != nil {
			schemes[id] = *entry.scheme
		}
	}
	if maps.Equal(p.schemes, schemes) {
		return false
	}
	p.schemes = schemes
	return true
}
