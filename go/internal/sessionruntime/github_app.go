// Port of mj-session-runtime/src/github_app.rs.

// GitHub App JWTs and installation access tokens owned by the controller.

package sessionruntime

import (
	"bytes"
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/workerstaging"
)

// The Rust module re-exports
// `mj_worker_staging::worker_binary::install_configured_session_github_token`
// (`workerstaging.InstallConfiguredSessionGithubToken`); Go uses it directly.

const tokenRefreshThreshold = 10 * time.Minute
const jwtBackdateSecs int64 = 60
const jwtLifetimeSecs int64 = 9 * 60
const githubAPIVersion = "2022-11-28"

// githubAppHTTPTimeout is the timeout of the provider's HTTP client.
const githubAppHTTPTimeout = 30 * time.Second

// ringRSAMinBits and ringRSAMaxBits are the modulus sizes of the keys `ring`
// accepts (RSA_PKCS1_2048_8192_SHA256): the Rust code could not load others,
// so neither does this.
const (
	ringRSAMinBits = 2048
	ringRSAMaxBits = 8192
)

// clock is the provider's source of the current time (tests replace it).
type clock func() time.Time

// ctxMutex is tokio's async mutex: waiting for it ends when ctx does, as
// dropping the lock future does. The zero value is an unlocked mutex.
type ctxMutex struct {
	once sync.Once
	slot chan struct{}
}

func (m *ctxMutex) init() { m.once.Do(func() { m.slot = make(chan struct{}, 1) }) }

func (m *ctxMutex) lock(ctx context.Context) error {
	m.init()
	select {
	case m.slot <- struct{}{}:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (m *ctxMutex) unlock() { <-m.slot }

// installationSlot is one owner's cached installation id behind its own lock
// (Rust's `Arc<tokio::sync::Mutex<Option<u64>>>`): concurrent lookups for one
// owner wait for the first.
type installationSlot struct {
	mu ctxMutex
	id *uint64
}

// tokenSlot is one token cache key's entry behind its own lock.
type tokenSlot struct {
	mu    ctxMutex
	entry *tokenEntry
}

// signingKeyCell is the lazily parsed App private key (Rust's
// `tokio::sync::OnceCell<Arc<RsaKeyPair>>`): an error is not cached.
type signingKeyCell struct {
	mu  ctxMutex
	key *rsa.PrivateKey
}

// set stores key when none is stored yet (OnceCell::set); false when one is.
func (c *signingKeyCell) set(key *rsa.PrivateKey) bool {
	if err := c.mu.lock(context.Background()); err != nil {
		return false
	}
	defer c.mu.unlock()
	if c.key != nil {
		return false
	}
	c.key = key
	return true
}

// getOrTryInit is OnceCell::get_or_try_init.
func (c *signingKeyCell) getOrTryInit(ctx context.Context, init func() (*rsa.PrivateKey, error)) (*rsa.PrivateKey, error) {
	if err := c.mu.lock(ctx); err != nil {
		return nil, err
	}
	defer c.mu.unlock()
	if c.key != nil {
		return c.key, nil
	}
	key, err := init()
	if err != nil {
		return nil, err
	}
	c.key = key
	return key, nil
}

// GithubAppTokenProvider: one controller process shares this cache between
// provisioning, resume, periodic worker reconciliation, and the token API.
type GithubAppTokenProvider struct {
	config core.GithubAppConfig
	http   *http.Client
	// userAgent is sent with every request; empty sends Go's default.
	userAgent     string
	apiBase       *url.URL
	now           clock
	signingKey    signingKeyCell
	mu            sync.Mutex
	installations map[string]*installationSlot
	tokens        map[string]*tokenSlot
}

// tokenCacheKey identifies one minted token: the installation, its
// repositories and its permissions. mapKey is its map key.
type tokenCacheKey struct {
	installationID uint64
	repositories   []string
	permissions    *core.GithubPermissionSet
}

// mapKey is the key's canonical text: equal keys, and only they, have it.
func (k tokenCacheKey) mapKey() string {
	encoded, err := json.Marshal(struct {
		InstallationID uint64                    `json:"installation_id"`
		Repositories   []string                  `json:"repositories"`
		Permissions    *core.GithubPermissionSet `json:"permissions"`
	}{k.installationID, k.repositories, k.permissions})
	if err != nil {
		panic(fmt.Sprintf("token cache key is not JSON: %v", err))
	}
	return string(encoded)
}

// InstallationScope is the App installation a set of repositories selects.
type InstallationScope struct {
	InstallationID uint64
}

type tokenEntry struct {
	token     string
	expiresAt time.Time
}

// jwtHeader is the App JWT header: `{"alg":"RS256","typ":"JWT"}`.
type jwtHeader struct {
	Alg string `json:"alg"`
	Typ string `json:"typ"`
}

// jwtClaims is the App JWT payload.
type jwtClaims struct {
	Iss string `json:"iss"`
	Iat int64  `json:"iat"`
	Exp int64  `json:"exp"`
}

// installationResponse is GitHub's installation answer (decoded, unknown
// fields ignored). Permissions is nil when GitHub sent none.
type installationResponse struct {
	ID          uint64             `json:"id"`
	Permissions *map[string]string `json:"permissions"`
}

// accessTokenResponse is GitHub's installation access token answer.
type accessTokenResponse struct {
	Token       string             `json:"token"`
	ExpiresAt   string             `json:"expires_at"`
	Permissions *map[string]string `json:"permissions"`
}

func newGithubAppTokenProvider(config core.GithubAppConfig) (*GithubAppTokenProvider, error) {
	if err := config.Validate(); err != nil {
		return nil, err
	}
	apiBase, err := url.Parse("https://api.github.com/")
	if err != nil {
		return nil, fmt.Errorf("parse GitHub API URL: %w", err)
	}
	return &GithubAppTokenProvider{
		config:        config,
		http:          &http.Client{Timeout: githubAppHTTPTimeout},
		userAgent:     "Mjolnir/" + core.PackageVersion,
		apiBase:       apiBase,
		now:           time.Now,
		installations: map[string]*installationSlot{},
		tokens:        map[string]*tokenSlot{},
	}, nil
}

// newTestGithubAppTokenProvider is Rust's cfg(test) `with_test_transport`.
func newTestGithubAppTokenProvider(config core.GithubAppConfig, httpClient *http.Client, apiBase *url.URL, now clock) *GithubAppTokenProvider {
	return &GithubAppTokenProvider{
		config:        config,
		http:          httpClient,
		apiBase:       apiBase,
		now:           now,
		installations: map[string]*installationSlot{},
		tokens:        map[string]*tokenSlot{},
	}
}

var (
	sharedGithubAppProvidersMu sync.Mutex
	sharedGithubAppProviders   = map[string]*GithubAppTokenProvider{}
)

// SharedGithubAppTokenProvider reuses one provider for the current App
// configuration so token calls made by separate controller operations still
// share a cache.
func SharedGithubAppTokenProvider(config *core.GithubAppConfig) (*GithubAppTokenProvider, error) {
	key, err := core.SerdeJSON(config)
	if err != nil {
		return nil, fmt.Errorf("encode GitHub App configuration: %w", err)
	}
	sharedGithubAppProvidersMu.Lock()
	defer sharedGithubAppProvidersMu.Unlock()
	if provider, found := sharedGithubAppProviders[string(key)]; found {
		return provider, nil
	}
	provider, err := newGithubAppTokenProvider(*config)
	if err != nil {
		return nil, err
	}
	sharedGithubAppProviders[string(key)] = provider
	return provider, nil
}

func (p *GithubAppTokenProvider) TokenForOwner(ctx context.Context, owner string) (string, error) {
	installationID, err := p.installationForOwner(ctx, owner)
	if err != nil {
		return "", err
	}
	return p.TokenForInstallation(ctx, installationID, nil, p.config.TokenPermissions)
}

func (p *GithubAppTokenProvider) TokenForRepositories(ctx context.Context, repositories []core.GithubRepository) (string, error) {
	scope, selectionErr := p.resolveRepositoryScope(ctx, nil, repositories)
	if selectionErr != nil {
		return "", selectionErr.IntoError()
	}
	if scope == nil {
		return "", errors.New("at least one repository is required")
	}
	return p.tokenForRepositories(ctx, scope.InstallationID, repositories, p.config.TokenPermissions)
}

// repositoryInstallation is the installation of the repository's owner.
// Whether that installation includes the repository is for the exchange to
// say (tokenForRepositories): a configured or cached installation cannot
// tell, so no lookup here does either.
func (p *GithubAppTokenProvider) repositoryInstallation(ctx context.Context, owner string, repository string) (uint64, error) {
	if !validRepository(repository) {
		return 0, fmt.Errorf("%s is not a valid GitHub repository name", core.RustDebugString(repository))
	}
	return p.installationForOwner(ctx, owner)
}

// TokenForOwnerRepoPairs selects the one App installation the bundle's
// repositories resolve to; nil scope when none is GitHub's or the App is not
// installed on one of them.
func (p *GithubAppTokenProvider) TokenForOwnerRepoPairs(ctx context.Context, bundleID string, repositories []core.GithubRepository) (*InstallationScope, *GithubBundleSelectionError) {
	return p.resolveRepositoryScope(ctx, &bundleID, repositories)
}

// resolveRepositoryScope is the one installation the repositories' owners
// resolve to. Every owner is looked up, so an owner without the App hides
// neither a provider failure nor a second installation. A bundle with such
// an owner selects no installation: its session gets no App token
// (TokenForSession). The repositories a person names for a token
// (bundleID nil) must all be covered. Whether the installation includes each
// repository is only known at the exchange (tokenForRepositories), so the
// answer here is the same whether an owner's installation is configured,
// cached or looked up.
func (p *GithubAppTokenProvider) resolveRepositoryScope(ctx context.Context, bundleID *string, repositories []core.GithubRepository) (*InstallationScope, *GithubBundleSelectionError) {
	selected := map[uint64][]string{}
	var uncovered []string
	for _, repository := range repositories {
		name := repository.Owner + "/" + repository.Repository
		installationID, err := p.repositoryInstallation(ctx, repository.Owner, repository.Repository)
		var notCovered repositoryNotCoveredByApp
		if errors.As(err, &notCovered) {
			uncovered = append(uncovered, name)
			continue
		}
		if err != nil {
			return nil, &GithubBundleSelectionError{Kind: GithubBundleSelectionErrorKindProvider, Err: fmt.Errorf("%s: %w", name, err)}
		}
		selected[installationID] = append(selected[installationID], name)
	}
	ids := make([]uint64, 0, len(selected))
	for id := range selected {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	if len(ids) > 1 {
		details := make([]string, len(ids))
		for index, id := range ids {
			details[index] = fmt.Sprintf("installation %d: %s", id, strings.Join(selected[id], ", "))
		}
		detail := strings.Join(details, "; ")
		var message string
		if bundleID != nil {
			message = fmt.Sprintf("bundle %s requires more than one GitHub App installation; v1 supports one installation per session (%s)",
				core.RustDebugString(*bundleID), detail)
		} else {
			message = fmt.Sprintf("selected repositories span more than one GitHub App installation (%s)", detail)
		}
		return nil, &GithubBundleSelectionError{Kind: GithubBundleSelectionErrorKindMultipleInstallations, Message: message}
	}
	if len(uncovered) > 0 {
		if bundleID != nil {
			return nil, nil
		}
		err := fmt.Errorf("%s: %w", strings.Join(uncovered, ", "), repositoryNotCoveredByApp{})
		return nil, &GithubBundleSelectionError{Kind: GithubBundleSelectionErrorKindProvider, Err: err}
	}
	if len(ids) == 0 {
		return nil, nil
	}
	return &InstallationScope{InstallationID: ids[0]}, nil
}

func (p *GithubAppTokenProvider) installationSlotFor(ownerKey string) *installationSlot {
	p.mu.Lock()
	defer p.mu.Unlock()
	slot, found := p.installations[ownerKey]
	if !found {
		slot = &installationSlot{}
		p.installations[ownerKey] = slot
	}
	return slot
}

func (p *GithubAppTokenProvider) tokenSlotFor(key string) *tokenSlot {
	p.mu.Lock()
	defer p.mu.Unlock()
	slot, found := p.tokens[key]
	if !found {
		slot = &tokenSlot{}
		p.tokens[key] = slot
	}
	return slot
}

// installationForOwner is the App installation of an account: the one
// [github.app.installations] names, else the one an earlier lookup found,
// else GitHub's answer for the organization or user.
func (p *GithubAppTokenProvider) installationForOwner(ctx context.Context, owner string) (uint64, error) {
	if !core.ValidGithubOwnerLogin(owner) {
		return 0, fmt.Errorf("%s is not a valid GitHub owner login", core.RustDebugString(owner))
	}
	ownerKey := asciiLower(owner)
	configured := make([]string, 0, len(p.config.Installations))
	for name := range p.config.Installations {
		configured = append(configured, name)
	}
	sort.Strings(configured)
	for _, name := range configured {
		if asciiLower(name) == ownerKey {
			return p.config.Installations[name], nil
		}
	}
	slot := p.installationSlotFor(ownerKey)
	if err := slot.mu.lock(ctx); err != nil {
		return 0, err
	}
	defer slot.mu.unlock()
	if slot.id != nil {
		return *slot.id, nil
	}

	id, lookupErr := p.lookupInstallation(ctx, []string{"orgs", owner, "installation"})
	if lookupErr != nil && lookupErr.NotFound {
		id, lookupErr = p.lookupInstallation(ctx, []string{"users", owner, "installation"})
	}
	if lookupErr != nil {
		return 0, lookupErr.intoError()
	}
	slot.id = &id
	return id, nil
}

// githubGet sends an authenticated GET of path to the GitHub API.
func (p *GithubAppTokenProvider) githubRequest(ctx context.Context, method string, target *url.URL, jwt string, body []byte) (*http.Response, error) {
	var reader io.Reader
	if body != nil {
		reader = bytes.NewReader(body)
	}
	request, err := http.NewRequestWithContext(ctx, method, target.String(), reader)
	if err != nil {
		return nil, err
	}
	request.Header.Set("Authorization", "Bearer "+jwt)
	request.Header.Set("Accept", "application/vnd.github+json")
	request.Header.Set("X-GitHub-Api-Version", githubAPIVersion)
	if p.userAgent != "" {
		request.Header.Set("User-Agent", p.userAgent)
	}
	if body != nil {
		request.Header.Set("Content-Type", "application/json")
	}
	return p.http.Do(request)
}

func (p *GithubAppTokenProvider) lookupInstallation(ctx context.Context, path []string) (uint64, *installationLookupError) {
	jwt, err := p.appJWT(ctx)
	if err != nil {
		return 0, &installationLookupError{Err: err}
	}
	target, err := p.apiURL(path)
	if err != nil {
		return 0, &installationLookupError{Err: err}
	}
	response, err := p.githubRequest(ctx, http.MethodGet, target, jwt, nil)
	if err != nil {
		return 0, &installationLookupError{Err: fmt.Errorf("reach the GitHub App installation API: %w", err)}
	}
	defer response.Body.Close()
	if response.StatusCode == http.StatusNotFound {
		return 0, &installationLookupError{NotFound: true}
	}
	if response.StatusCode < 200 || response.StatusCode > 299 {
		return 0, &installationLookupError{Err: fmt.Errorf("GitHub App installation lookup failed with HTTP %d", response.StatusCode)}
	}
	var installation installationResponse
	if err := decodeGithubJSON(response.Body, &installation); err != nil {
		return 0, &installationLookupError{Err: fmt.Errorf("decode GitHub App installation response: %w", err)}
	}
	if installation.ID == 0 {
		return 0, &installationLookupError{Err: errors.New("GitHub returned an invalid installation ID")}
	}
	return installation.ID, nil
}

// decodeGithubJSON reads a response body the way reqwest's `json` does into
// a serde type that ignores unknown fields.
func decodeGithubJSON(body io.Reader, into any) error {
	data, err := io.ReadAll(body)
	if err != nil {
		return err
	}
	return core.SerdeDecodeStruct(data, into, false)
}

func (p *GithubAppTokenProvider) TokenForInstallation(ctx context.Context, installationID uint64, repositories []string, permissions *core.GithubPermissionSet) (string, error) {
	if installationID == 0 {
		return "", errors.New("installation ID must be positive")
	}
	lowered := make([]string, len(repositories))
	for index, repository := range repositories {
		lowered[index] = asciiLower(repository)
	}
	slices.Sort(lowered)
	lowered = slices.Compact(lowered)
	var copied *core.GithubPermissionSet
	if permissions != nil {
		clone := make(core.GithubPermissionSet, len(*permissions))
		for name, level := range *permissions {
			clone[name] = level
		}
		copied = &clone
	}
	key := tokenCacheKey{installationID: installationID, repositories: lowered, permissions: copied}
	cache := p.tokenSlotFor(key.mapKey())
	if err := cache.mu.lock(ctx); err != nil {
		return "", err
	}
	defer cache.mu.unlock()
	now := p.now()
	if cache.entry != nil && cache.entry.expiresAt.Sub(now) >= tokenRefreshThreshold {
		return cache.entry.token, nil
	}

	entry, err := p.mintInstallationToken(ctx, installationID, lowered, permissions)
	if err != nil {
		var grant permissionGrantError
		var rejected exchangeRejected
		if errors.As(err, &grant) || errors.As(err, &rejected) {
			return "", err
		}
		if cache.entry != nil && cache.entry.expiresAt.After(now) {
			slog.Warn("could not refresh GitHub App installation token; using its still-valid cached token",
				"installation_id", installationID, "error", err.Error())
			return cache.entry.token, nil
		}
		return "", err
	}
	cache.entry = &entry
	return entry.token, nil
}

func (p *GithubAppTokenProvider) mintInstallationToken(ctx context.Context, installationID uint64, repositories []string, permissions *core.GithubPermissionSet) (tokenEntry, error) {
	jwt, err := p.appJWT(ctx)
	if err != nil {
		return tokenEntry{}, err
	}
	if permissions != nil {
		installation, err := p.installationDetails(ctx, installationID, jwt)
		if err != nil {
			return tokenEntry{}, err
		}
		if installation.Permissions == nil {
			return tokenEntry{}, newPermissionGrantError(fmt.Sprintf("GitHub installation %d response omitted permissions", installationID))
		}
		if err := validateRequestedPermissions(installationID, *permissions, *installation.Permissions); err != nil {
			return tokenEntry{}, err
		}
	}
	body := map[string]any{}
	if len(repositories) > 0 {
		body["repositories"] = repositories
	}
	if permissions != nil {
		body["permissions"] = permissions
	}
	encoded, err := json.Marshal(body)
	if err != nil {
		return tokenEntry{}, err
	}
	target, err := p.apiURL([]string{"app", "installations", fmt.Sprint(installationID), "access_tokens"})
	if err != nil {
		return tokenEntry{}, err
	}
	response, err := p.githubRequest(ctx, http.MethodPost, target, jwt, encoded)
	if err != nil {
		return tokenEntry{}, fmt.Errorf("reach the GitHub App access-token API: %w", err)
	}
	defer response.Body.Close()
	if response.StatusCode == http.StatusNotFound ||
		(len(repositories) > 0 && response.StatusCode == http.StatusUnprocessableEntity) {
		return tokenEntry{}, exchangeRejected{fmt.Sprintf("GitHub App access-token exchange failed with HTTP %d", response.StatusCode)}
	}
	if response.StatusCode < 200 || response.StatusCode > 299 {
		return tokenEntry{}, fmt.Errorf("GitHub App access-token exchange failed with HTTP %d", response.StatusCode)
	}
	var minted accessTokenResponse
	if err := decodeGithubJSON(response.Body, &minted); err != nil {
		return tokenEntry{}, fmt.Errorf("decode GitHub App access-token response: %w", err)
	}
	if permissions != nil {
		if minted.Permissions == nil {
			return tokenEntry{}, newPermissionGrantError("GitHub installation token response omitted permissions")
		}
		if err := validateMintedPermissions(installationID, *permissions, *minted.Permissions); err != nil {
			return tokenEntry{}, err
		}
	}
	if minted.Token == "" {
		return tokenEntry{}, errors.New("GitHub returned an empty installation token")
	}
	parsed, err := time.Parse(time.RFC3339, minted.ExpiresAt)
	if err != nil {
		return tokenEntry{}, fmt.Errorf("GitHub returned an invalid installation-token expiry: %w", err)
	}
	seconds := parsed.Unix()
	if seconds < 0 {
		return tokenEntry{}, errors.New("GitHub returned an invalid installation-token expiry")
	}
	expiresAt := time.Unix(seconds, 0)
	if !expiresAt.After(p.now()) {
		return tokenEntry{}, errors.New("GitHub returned an expired installation token")
	}
	return tokenEntry{token: minted.Token, expiresAt: expiresAt}, nil
}

func (p *GithubAppTokenProvider) installationDetails(ctx context.Context, installationID uint64, jwt string) (installationResponse, error) {
	target, err := p.apiURL([]string{"app", "installations", fmt.Sprint(installationID)})
	if err != nil {
		return installationResponse{}, err
	}
	response, err := p.githubRequest(ctx, http.MethodGet, target, jwt, nil)
	if err != nil {
		return installationResponse{}, fmt.Errorf("reach the GitHub App installation details API: %w", err)
	}
	defer response.Body.Close()
	if response.StatusCode == http.StatusNotFound {
		return installationResponse{}, exchangeRejected{"GitHub App installation details lookup failed with HTTP 404"}
	}
	if response.StatusCode < 200 || response.StatusCode > 299 {
		return installationResponse{}, fmt.Errorf("GitHub App installation details lookup failed with HTTP %d", response.StatusCode)
	}
	var installation installationResponse
	if err := decodeGithubJSON(response.Body, &installation); err != nil {
		return installationResponse{}, fmt.Errorf("decode GitHub App installation details: %w", err)
	}
	if installation.ID != installationID {
		return installationResponse{}, fmt.Errorf("GitHub returned installation %d while checking installation %d", installation.ID, installationID)
	}
	return installation, nil
}

// Check permissions on the same open file we read, even if the path is replaced.
func readPrivateKeyFile(path string) ([]byte, error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("open GitHub App private key %s: %w", path, err)
	}
	defer file.Close() //nolint:errcheck // read-only handle
	if err := checkPrivateKeyFile(file); err != nil {
		return nil, err
	}
	contents, err := io.ReadAll(file)
	if err != nil {
		return nil, fmt.Errorf("read GitHub App private key %s: %w", path, err)
	}
	return contents, nil
}

func (p *GithubAppTokenProvider) appJWT(ctx context.Context) (string, error) {
	path := p.config.PrivateKeyPath
	key, err := p.signingKey.getOrTryInit(ctx, func() (*rsa.PrivateKey, error) {
		contents, err := readPrivateKeyFile(path)
		if err != nil {
			return nil, err
		}
		return parsePrivateKey(contents)
	})
	if err != nil {
		return "", err
	}
	return mintAppJWT(&p.config, key, p.now())
}

func (p *GithubAppTokenProvider) apiURL(segments []string) (*url.URL, error) {
	if p.apiBase.Opaque != "" {
		return nil, errors.New("GitHub API base URL cannot accept path segments")
	}
	target := *p.apiBase
	escaped := make([]string, len(segments))
	for index, segment := range segments {
		escaped[index] = url.PathEscape(segment)
	}
	target.Path = "/" + strings.Join(segments, "/")
	target.RawPath = "/" + strings.Join(escaped, "/")
	target.RawQuery = ""
	target.Fragment = ""
	return &target, nil
}

// githubPermissionRank is the rank of a level GitHub names: none, read,
// write and admin.
func githubPermissionRank(level string) (int, bool) {
	switch level {
	case "none":
		return 0, true
	case "read":
		return 1, true
	case "write":
		return 2, true
	case "admin":
		return 3, true
	}
	return 0, false
}

func requestedPermissionRank(level core.GithubPermissionLevel) int {
	if level == core.GithubPermissionLevelWrite {
		return 2
	}
	return 1
}

func sortedPermissionNames[V any](permissions map[string]V) []string {
	names := make([]string, 0, len(permissions))
	for name := range permissions {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

func validateRequestedPermissions(installationID uint64, requested core.GithubPermissionSet, installed map[string]string) error {
	for _, permission := range sortedPermissionNames(requested) {
		requestedLevel := requested[permission]
		actualLevel, present := installed[permission]
		actualRank := 0
		if present {
			rank, known := githubPermissionRank(actualLevel)
			if !known {
				return newPermissionGrantError(fmt.Sprintf("GitHub installation %d returned unsupported level %s for permission %s",
					installationID, core.RustDebugString(actualLevel), core.RustDebugString(permission)))
			}
			actualRank = rank
		}
		if actualRank < requestedPermissionRank(requestedLevel) {
			shown := "none"
			if present {
				shown = actualLevel
			}
			return newPermissionGrantError(fmt.Sprintf("GitHub installation %d grants %s for permission %s, but %s was requested",
				installationID, shown, core.RustDebugString(permission), requestedLevel.AsStr()))
		}
	}
	return nil
}

func validateMintedPermissions(installationID uint64, requested core.GithubPermissionSet, granted map[string]string) error {
	if err := validateRequestedPermissions(installationID, requested, granted); err != nil {
		return err
	}
	for _, permission := range sortedPermissionNames(granted) {
		actualLevel := granted[permission]
		requestedLevel, asked := requested[permission]
		if !asked {
			return newPermissionGrantError(fmt.Sprintf("GitHub installation token for installation %d includes unrequested permission %s",
				installationID, core.RustDebugString(permission)))
		}
		actualRank, known := githubPermissionRank(actualLevel)
		if !known {
			return newPermissionGrantError(fmt.Sprintf("GitHub installation token for installation %d returned unsupported level %s for permission %s",
				installationID, core.RustDebugString(actualLevel), core.RustDebugString(permission)))
		}
		if actualRank > requestedPermissionRank(requestedLevel) {
			return newPermissionGrantError(fmt.Sprintf("GitHub installation token for installation %d has %s for permission %s, but %s was requested",
				installationID, actualLevel, core.RustDebugString(permission), requestedLevel.AsStr()))
		}
	}
	return nil
}

// permissionGrantError is the error marker for a permission the installation
// does not grant.
type permissionGrantError struct{ message string }

func (e permissionGrantError) Error() string { return e.message }

func newPermissionGrantError(message string) error {
	return permissionGrantError{message: message}
}

// GithubBundleSelectionErrorKind says why a bundle's repositories could not
// select one App installation.
type GithubBundleSelectionErrorKind int

const (
	GithubBundleSelectionErrorKindUnknownBundle GithubBundleSelectionErrorKind = iota
	GithubBundleSelectionErrorKindMultipleInstallations
	GithubBundleSelectionErrorKindProvider
)

// GithubBundleSelectionError is why a bundle's GitHub repositories could not
// select one App installation: a kind with its message (UnknownBundle,
// MultipleInstallations) or the provider's error.
type GithubBundleSelectionError struct {
	Kind    GithubBundleSelectionErrorKind
	Message string
	Err     error
}

func (e *GithubBundleSelectionError) Error() string {
	if e.Kind == GithubBundleSelectionErrorKindProvider {
		return e.Err.Error()
	}
	return e.Message
}

func (e *GithubBundleSelectionError) IntoError() error {
	if e.Kind == GithubBundleSelectionErrorKindProvider {
		return e.Err
	}
	return errors.New(e.Message)
}

// ValidateBundleInstallations rejects a new bundle before admitting its
// session when its repositories resolve to more than one App installation or
// GitHub cannot say which installation they use. A bundle with a repository
// the App is not installed on is admitted; its session gets no App token.
func ValidateBundleInstallations(ctx context.Context, config *core.Config, bundleID string, executor core.CommandExecutor) *GithubBundleSelectionError {
	if config.Github.SessionTokenPath != nil {
		return nil
	}
	app := config.Github.App
	if app == nil {
		return nil
	}
	bundle, found := config.Bundles[bundleID]
	if !found {
		return &GithubBundleSelectionError{
			Kind:    GithubBundleSelectionErrorKindUnknownBundle,
			Message: fmt.Sprintf("unknown bundle %s", core.RustDebugString(bundleID)),
		}
	}
	provider, err := SharedGithubAppTokenProvider(app)
	if err != nil {
		return &GithubBundleSelectionError{Kind: GithubBundleSelectionErrorKindProvider, Err: err}
	}
	repositories, err := githubRepositories(&bundle, executor)
	if err != nil {
		return &GithubBundleSelectionError{Kind: GithubBundleSelectionErrorKindProvider, Err: err}
	}
	if _, selectionErr := provider.TokenForOwnerRepoPairs(ctx, bundleID, repositories); selectionErr != nil {
		return selectionErr
	}
	return nil
}

// TokenForSession resolves this session's GitHub credential, using the App
// installation selected by its accepted repository bundle; nil when there is
// none.
func TokenForSession(ctx context.Context, config *core.Config, state *core.StateState, sessionID string) (*string, error) {
	token, err := sessionTokenOverride(ctx, &config.Github)
	if err != nil {
		return nil, err
	}
	if token != nil {
		return token, nil
	}
	if config.Github.App == nil {
		return controllerTokenPointer(ctx), nil
	}
	return AppTokenForSession(ctx, config, state, sessionID)
}

// controllerTokenPointer is the controller's own GitHub token, nil when it
// has none.
func controllerTokenPointer(ctx context.Context) *string {
	credential, ok := ControllerGithubCredential(ctx)
	if !ok {
		return nil
	}
	return &credential.Token
}

// TokenForRepository resolves a credential scoped to the repository being
// watched.
func TokenForRepository(ctx context.Context, config *core.Config, state *core.StateState, owner string, repo string, fallbackSessionID string) (*string, error) {
	token, err := sessionTokenOverride(ctx, &config.Github)
	if err != nil {
		return nil, err
	}
	if token != nil {
		return token, nil
	}
	app := config.Github.App
	if app == nil {
		return controllerTokenPointer(ctx), nil
	}
	provider, err := SharedGithubAppTokenProvider(app)
	if err != nil {
		return nil, err
	}
	token, err = repositoryAppToken(ctx, provider, app, owner, repo)
	if err != nil {
		return nil, err
	}
	if token != nil {
		return token, nil
	}
	return controllerTokenPointer(ctx), nil
}

func repositoryAppToken(ctx context.Context, provider *GithubAppTokenProvider, app *core.GithubAppConfig, owner string, repo string) (*string, error) {
	id, err := provider.repositoryInstallation(ctx, owner, repo)
	if err != nil {
		return noTokenWhenUncovered("", err)
	}
	return noTokenWhenUncovered(provider.tokenForRepositories(ctx, id, []core.GithubRepository{{Owner: owner, Repository: repo}}, app.SessionPermissions))
}

// tokenForRepositories is a token of installationID for repositories. The
// configured installations and the per-owner cache name an owner's
// installation, not the repositories it includes, and GitHub refuses an
// exchange for a repository the installation does not include with the same
// HTTP 422 as any other invalid exchange (or 404 once the installation is
// gone), and a permission the installation does not grant is refused before
// GitHub sees the repositories. So a refused exchange asks GitHub for each
// repository's installation: one it does not find is repositoryNotCoveredByApp, naming
// it; one in another installation means the owner's installation is stale,
// which is an error; when all are still in it, the refusal stands.
func (p *GithubAppTokenProvider) tokenForRepositories(ctx context.Context, installationID uint64, repositories []core.GithubRepository, permissions *core.GithubPermissionSet) (string, error) {
	names := make([]string, len(repositories))
	for index, repository := range repositories {
		names[index] = repository.Repository
	}
	token, err := p.TokenForInstallation(ctx, installationID, names, permissions)
	var rejected exchangeRejected
	var grant permissionGrantError
	if !(errors.As(err, &rejected) || errors.As(err, &grant)) || len(repositories) == 0 {
		return token, err
	}
	var uncovered []string
	for _, repository := range repositories {
		name := repository.Owner + "/" + repository.Repository
		found, lookupErr := p.lookupInstallation(ctx, []string{"repos", repository.Owner, repository.Repository, "installation"})
		switch {
		case lookupErr != nil && lookupErr.NotFound:
			uncovered = append(uncovered, name)
		case lookupErr != nil:
			return "", fmt.Errorf("%w; check whether the GitHub App still covers %s: %w", err, name, lookupErr.Err)
		case found != installationID:
			return "", fmt.Errorf("%w: GitHub lists %s in GitHub App installation %d, not installation %d; correct [github.app.installations], or restart the daemon if the App was reinstalled", err, name, found, installationID)
		}
	}
	if len(uncovered) > 0 {
		return "", fmt.Errorf("%s: %w", strings.Join(uncovered, ", "), repositoryNotCoveredByApp{})
	}
	return "", err
}

// noTokenWhenUncovered is a minted token, or nil when the App is not
// installed on a repository it needs: the App has no token for it then,
// which is not a failure. Other errors stay errors.
func noTokenWhenUncovered(token string, err error) (*string, error) {
	if err != nil {
		var uncovered repositoryNotCoveredByApp
		if errors.As(err, &uncovered) {
			return nil, nil
		}
		return nil, err
	}
	return &token, nil
}

func AppTokenForSession(ctx context.Context, config *core.Config, state *core.StateState, sessionID string) (*string, error) {
	app := config.Github.App
	if app == nil {
		return nil, nil
	}
	session := state.Sessions.GetShared(sessionID)
	if session == nil {
		return nil, fmt.Errorf("unknown session %s", sessionID)
	}
	bundle := session.ProjectBundle(config)
	if bundle == nil {
		return nil, nil
	}
	var repositories []core.GithubRepository
	if session.Project != nil {
		repositories = session.Project.GithubRepositories()
	} else {
		var err error
		if repositories, err = githubRepositories(bundle, core.ProcessExecutor{}); err != nil {
			return nil, err
		}
	}
	return SessionAppToken(ctx, app, session.BundleID, repositories)
}

// SessionAppToken is the App token of a session whose project has these
// GitHub repositories, whatever transport their checkouts use: `gh` uses it
// by repository, a container fetches every GitHub repository over HTTPS with
// it, and a failed SSH fetch retries over HTTPS with it. It is one token
// from the one installation that covers all of them. Nil when there are
// none, or when the App is not installed on one of them: the session then
// holds no token, and a bare session's `gh` and Git use the target's own
// login (#2938). Repositories over several installations stay an error.
func SessionAppToken(ctx context.Context, app *core.GithubAppConfig, bundleID string, repositories []core.GithubRepository) (*string, error) {
	provider, err := SharedGithubAppTokenProvider(app)
	if err != nil {
		return nil, err
	}
	scope, selectionErr := provider.TokenForOwnerRepoPairs(ctx, bundleID, repositories)
	if selectionErr != nil {
		return nil, selectionErr.IntoError()
	}
	if scope == nil {
		return nil, nil
	}
	return noTokenWhenUncovered(provider.tokenForRepositories(ctx, scope.InstallationID, repositories, app.SessionPermissions))
}

func GithubTokenForSession(ctx context.Context, sessionID string, github core.GithubConfig) (*string, error) {
	if github.SessionTokenPath != nil {
		return sessionTokenOverride(ctx, &github)
	}
	if github.App == nil {
		credential, err := lookupGithubCredential(ctx)
		if credential == nil {
			return nil, err
		}
		return &credential.Token, nil
	}
	// Rust's `.await.context("load controller for GitHub credential sync")??`
	// names only a failed task; the load's own error passes through as it is.
	config, state, err := store.LoadConfigAndState()
	if err != nil {
		return nil, err
	}
	// The source was chosen from the caller's settings, the ones a sync
	// target is admitted against; the stored ones may be a newer revision
	// the daemon has not taken yet, and must not choose it again.
	config.Github = github
	return AppTokenForSession(ctx, &config, &state, sessionID)
}

func sessionTokenOverride(ctx context.Context, github *core.GithubConfig) (*string, error) {
	if github.SessionTokenPath == nil {
		return nil, nil
	}
	token, configured, err := workerstaging.ConfiguredSessionGithubToken(github)
	if err != nil {
		return nil, err
	}
	if !configured {
		return nil, nil
	}
	return &token, nil
}

// githubRepositories is the GitHub repositories of a configured bundle. Its
// local paths are on this machine, so their remotes are read here.
func githubRepositories(bundle *core.ProjectBundle, executor core.CommandExecutor) ([]core.GithubRepository, error) {
	var repositories []core.GithubRepository
	for index := range bundle.Repositories {
		repository := &bundle.Repositories[index]
		source := repository.Github
		if source == nil && repository.Local != nil {
			resolved, err := core.ResolveRepository(repository, executor)
			if err != nil {
				return nil, err
			}
			source = &resolved.FetchURL
		}
		if source == nil {
			continue
		}
		if owner, name, ok := core.GithubOwnerRepo(*source); ok {
			repositories = append(repositories, core.GithubRepository{Owner: owner, Repository: name})
		}
	}
	return core.SortedGithubRepositories(repositories), nil
}

// installationLookupError is why an installation lookup failed: NotFound, or
// another error.
type installationLookupError struct {
	NotFound bool
	Err      error
}

// repositoryNotCoveredByApp is the error of a repository the App is not
// installed on.
type repositoryNotCoveredByApp struct{}

func (repositoryNotCoveredByApp) Error() string {
	return "no GitHub App installation was found for this owner or repository"
}

// exchangeRejected is GitHub refusing an access-token exchange with HTTP 404,
// or with HTTP 422 for a repository-scoped one: a repository may have left
// the installation, the installation may be gone, or the request is invalid
// for another reason (tokenForRepositories tells them apart).
type exchangeRejected struct{ message string }

func (e exchangeRejected) Error() string { return e.message }

func (e *installationLookupError) intoError() error {
	if e.NotFound {
		return repositoryNotCoveredByApp{}
	}
	return e.Err
}

func validRepository(repository string) bool {
	if repository == "" || len(repository) > 100 || repository == "." || repository == ".." {
		return false
	}
	for index := 0; index < len(repository); index++ {
		b := repository[index]
		if !(b >= 'a' && b <= 'z' || b >= 'A' && b <= 'Z' || b >= '0' && b <= '9' || b == '-' || b == '_' || b == '.') {
			return false
		}
	}
	return true
}

func parsePrivateKey(pemBytes []byte) (*rsa.PrivateKey, error) {
	if !utf8.Valid(pemBytes) {
		return nil, errors.New("GitHub App private key is not UTF-8 PEM")
	}
	text := string(pemBytes)
	var label, body string
	found := false
	for _, candidate := range []struct{ label, begin, end string }{
		{"RSA PRIVATE KEY", "-----BEGIN RSA PRIVATE KEY-----", "-----END RSA PRIVATE KEY-----"},
		{"PRIVATE KEY", "-----BEGIN PRIVATE KEY-----", "-----END PRIVATE KEY-----"},
	} {
		rest, hasBegin := strings.CutPrefix(text, candidate.begin)
		if !hasBegin {
			continue
		}
		between, _, hasEnd := strings.Cut(rest, candidate.end)
		if !hasEnd {
			continue
		}
		label, body, found = candidate.label, between, true
		break
	}
	if !found {
		return nil, errors.New("GitHub App key must be an RSA PKCS#1 or PKCS#8 PEM private key")
	}
	compact := make([]byte, 0, len(body))
	for index := 0; index < len(body); index++ {
		switch body[index] {
		case ' ', '\t', '\n', '\r', '\f':
		default:
			compact = append(compact, body[index])
		}
	}
	der, err := base64.StdEncoding.Strict().DecodeString(string(compact))
	if err != nil {
		return nil, fmt.Errorf("decode GitHub App PEM private key: %w", err)
	}
	var key *rsa.PrivateKey
	switch label {
	case "PRIVATE KEY":
		parsed, parseErr := x509.ParsePKCS8PrivateKey(der)
		if parseErr == nil {
			if rsaKey, ok := parsed.(*rsa.PrivateKey); ok {
				key = rsaKey
			}
		}
	case "RSA PRIVATE KEY":
		parsed, parseErr := x509.ParsePKCS1PrivateKey(der)
		if parseErr == nil {
			key = parsed
		}
	}
	if key == nil || key.Validate() != nil || key.N.BitLen() < ringRSAMinBits || key.N.BitLen() > ringRSAMaxBits {
		return nil, errors.New("GitHub App PEM does not contain a valid RSA private key")
	}
	return key, nil
}

func mintAppJWT(config *core.GithubAppConfig, key *rsa.PrivateKey, now time.Time) (string, error) {
	seconds := now.Unix()
	if seconds < 0 {
		return "", errors.New("system clock is before the Unix epoch")
	}
	header, err := json.Marshal(jwtHeader{Alg: "RS256", Typ: "JWT"})
	if err != nil {
		return "", err
	}
	claims, err := json.Marshal(jwtClaims{
		Iss: fmt.Sprint(config.AppID),
		Iat: seconds - jwtBackdateSecs,
		Exp: seconds + jwtLifetimeSecs,
	})
	if err != nil {
		return "", err
	}
	signingInput := base64.RawURLEncoding.EncodeToString(header) + "." + base64.RawURLEncoding.EncodeToString(claims)
	digest := sha256.Sum256([]byte(signingInput))
	signature, err := rsa.SignPKCS1v15(rand.Reader, key, crypto.SHA256, digest[:])
	if err != nil {
		return "", errors.New("sign GitHub App JWT")
	}
	return signingInput + "." + base64.RawURLEncoding.EncodeToString(signature), nil
}
