package core

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

const vibeSignInKeyLabel = "Mistral sign-in key"

// maxVibeSignInKeyBytes is the bound the other stored tokens use; a Mistral
// key has 45 characters.
const maxVibeSignInKeyBytes = MaxClaudeOauthTokenBytes

// VibeSignInKeyPath is where `mj login` keeps the Mistral key of the Vibe
// profile whose home is home. The file is Mjolnir's own: Vibe does not read
// it and staging does not copy it.
func VibeSignInKeyPath(home string) string { return filepath.Join(home, "mjolnir-api-key") }

// WriteVibeSignInKey stores the key a sign-in created. This one atomic write
// is all a sign-in changes, because the stored key wins over every other
// source (resolveVibeKey).
func WriteVibeSignInKey(home, key string) error {
	token, err := validateOpaqueToken(vibeSignInKeyLabel, maxVibeSignInKeyBytes, []byte(key))
	if err != nil {
		return err
	}
	return writeTokenFile(vibeSignInKeyLabel, VibeSignInKeyPath(home), token)
}

// PrepareVibeSignInKeyPath is prepareTokenPath for the key
// WriteVibeSignInKey stores in home.
func PrepareVibeSignInKeyPath(home string) error {
	return prepareTokenPath(vibeSignInKeyLabel, VibeSignInKeyPath(home))
}

// VibeIssuedKey is the key Vibe itself saved in home's `.env` after a
// sign-in.
func VibeIssuedKey(home string) (string, error) {
	name, _ := HarnessKindVibe.APIKeyVariable()
	path := filepath.Join(home, ".env")
	data, err := os.ReadFile(path)
	if err != nil {
		return "", fmt.Errorf("read the key Vibe saved: %w", err)
	}
	key := parseDotenv(string(data), name)
	if key == nil || strings.TrimSpace(*key) == "" {
		return "", fmt.Errorf("%s holds no %s", path, name)
	}
	return *key, nil
}

// resolveVibeKey decides the key a Vibe profile authenticates with: the one
// `mj login` stored, then the profile's own `environment` entry, then the
// environment Mjolnir started with. A stored key that cannot be read is
// reported, because another key would bill sessions elsewhere unnoticed.
func (h *HarnessProfile) resolveVibeKey(name string) {
	home, err := ExpandLocal(h.Home)
	if err != nil {
		home = h.Home
	}
	data, stored, err := readTokenFile(vibeSignInKeyLabel, VibeSignInKeyPath(home))
	if err == nil && stored {
		var key string
		if key, err = validateOpaqueToken(vibeSignInKeyLabel, maxVibeSignInKeyBytes, data); err == nil {
			h.Environment.supply(name, key, ValueOriginSignIn)
			return
		}
	}
	if err != nil {
		h.Environment.refuse(name, err)
		return
	}
	h.Environment.inherit(name)
}
