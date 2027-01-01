// Port of mj-worker-staging/src/worker_binary/catalog.rs.

package workerstaging

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"unicode/utf8"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/launchfence"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
)

// CatalogFetch returns the raw catalog from the chosen execution host.
type CatalogFetch func(core.CodexCatalogRequest) ([]byte, error)

// CatalogNetwork supplies the session's network settings to its helper.
// The zero value is for discovery, which uses the daemon's environment.
type CatalogNetwork struct {
	workingDir  string
	environment map[string]string
}

func CatalogNetworkFor(profile *core.HarnessProfile, site core.LaunchSite, workingDir string) CatalogNetwork {
	return CatalogNetwork{
		workingDir:  workingDir,
		environment: core.CodexCatalogEnvironment(profile.EnvironmentAt(site), site.OS),
	}
}

// A relative CA path can identify a different trust store in each checkout.
func (n CatalogNetwork) cacheEnvironment(os core.SshHostOs) map[string]string {
	paths := core.SplitPathListForTarget(n.environment["SSL_CERT_DIR"], os)
	paths = append(paths, n.environment["SSL_CERT_FILE"], n.environment["CODEX_CA_CERTIFICATE"])
	for _, path := range paths {
		if path != "" && !core.IsAbsoluteForSSH(os, path) {
			settings := maps.Clone(n.environment)
			settings["working_dir"] = n.workingDir
			return settings
		}
	}
	return n.environment
}

// StagedCatalogFile is the catalog file Mjolnir writes into a staged Codex
// home, and the key it points `config.toml` at. Relative to `CODEX_HOME`, so
// the staged copy works unchanged on any target.
const StagedCatalogFile = "models.json"

// CatalogCacheKey separates accounts and explicit routes without retaining
// the bearer key, proxy credentials or trust settings.
func CatalogCacheKey(baseURL, apiKey string, environment map[string]string) string {
	account := sha256.Sum256([]byte(apiKey))
	if len(environment) == 0 {
		return fmt.Sprintf("catalog:%x:%s", account, baseURL)
	}
	// Sort and length-prefix the fields so arbitrary values are unambiguous.
	route := sha256.New()
	for _, name := range slices.Sorted(maps.Keys(environment)) {
		value := environment[name]
		_, _ = fmt.Fprintf(route, "%d:%s%d:%s", len(name), name, len(value), value)
	}
	return fmt.Sprintf("catalog:%x+%x:%s", account, route.Sum(nil), baseURL)
}

// CatalogCache is where a fetched catalog is remembered so a provider outage
// cannot block a launch. The daemon's memory is one implementation; a test
// can supply another. key is CatalogCacheKey of the provider the body came
// from.
type CatalogCache interface {
	// Load is the body stored for profileID and key, if any.
	Load(profileID string, key string) (string, bool)
	Store(profileID string, key string, body string)
}

// SharedCatalogCache identifies the network where a provider was reached.
// A hostname (especially localhost) can mean different providers on different
// targets. Borrowed workers in the same runtime share its catalog. The zero
// value is this machine, including local discovery.
type SharedCatalogCache struct {
	connection, engine, containerID, region, instanceID string
}

func CatalogCacheFor(backend *core.TargetsTargetLocator) SharedCatalogCache {
	engine, _ := backend.ContainerEngine()
	return SharedCatalogCache{
		connection:  core.StorageConnectionOf(backend.SSH),
		engine:      engine,
		containerID: backend.ContainerID,
		region:      backend.Region,
		instanceID:  backend.InstanceID,
	}
}

type catalogEntry struct {
	network      SharedCatalogCache
	profile, key string
}

// catalogValue is a cached body and the environment whose retirement removes
// it. An empty env is never removed.
type catalogValue struct {
	body, env string
}

var catalogs = struct {
	sync.Mutex
	entries map[catalogEntry]catalogValue
}{entries: make(map[catalogEntry]catalogValue)}

func (c SharedCatalogCache) Load(profileID string, key string) (string, bool) {
	catalogs.Lock()
	defer catalogs.Unlock()
	value, ok := catalogs.entries[catalogEntry{c, profileID, key}]
	return value.body, ok
}

func (c SharedCatalogCache) Store(profileID string, key string, body string) {
	c.store(profileID, key, body, "")
}

func (c SharedCatalogCache) store(profileID, key, body, env string) {
	catalogs.Lock()
	defer catalogs.Unlock()
	catalogs.entries[catalogEntry{c, profileID, key}] = catalogValue{body, env}
}

// WithEnvironment returns a cache whose stores are removed by
// ForgetCatalogCacheForEnvironment(envID). Only a container, Nitro or EC2
// runtime is tagged, because its identity dies with the environment; a local
// or SSH bare target, or an empty envID, keeps entries for good.
func (c SharedCatalogCache) WithEnvironment(envID string) CatalogCache {
	if envID == "" || (c.containerID == "" && c.instanceID == "") {
		return c
	}
	return environmentCatalogCache{SharedCatalogCache: c, env: envID}
}

type environmentCatalogCache struct {
	SharedCatalogCache
	env string
}

func (c environmentCatalogCache) Store(profileID string, key string, body string) {
	c.store(profileID, key, body, c.env)
}

// ForgetCatalogCacheForEnvironment removes every catalog stored through
// WithEnvironment(envID). An empty envID removes nothing.
func ForgetCatalogCacheForEnvironment(envID string) {
	if envID == "" {
		return
	}
	catalogs.Lock()
	defer catalogs.Unlock()
	maps.DeleteFunc(catalogs.entries, func(_ catalogEntry, value catalogValue) bool { return value.env == envID })
}

// StageCodexCatalog gives a staged Codex home the model catalog its provider
// advertises.
//
// Codex can discover some gateway catalogs itself. Mjolnir also supports
// plain OpenAI model lists, per-profile overrides and Guardian selection.
// Only provider outages can use a cached response from the same site.
func StageCodexCatalog(profileID string, profile *core.HarnessProfile, destination string, site core.LaunchSite, network CatalogNetwork, fetch CatalogFetch, cache CatalogCache) error {
	provider, err := profile.CodexProvider()
	if err != nil {
		return err
	}
	if provider == nil {
		return nil
	}
	custom := provider.Custom()
	if custom == nil {
		// Codex owns model discovery for its built-in providers, including
		// Bedrock's bundled catalog. Do not try to fetch `/models` from them.
		return nil
	}
	apiKey, ok := profile.CodexProviderAPIKeyFrom(*provider, site)
	if !ok {
		// Only an `env_key` provider whose variable is unset, or withheld
		// from the harness at site (core.HarnessWithholds), reaches this;
		// EnsureReadyAt names that variable before anything stages the
		// profile.
		envKey := "provider key"
		if custom.EnvKey != nil {
			envKey = *custom.EnvKey
		}
		return fmt.Errorf("profile %s has no %s value to read its model catalog with", core.RustDebugString(profileID), envKey)
	}
	url := strings.TrimRight(custom.BaseURL, "/") + "/models"
	request := core.CodexCatalogRequest{
		URL:         url,
		APIKey:      apiKey,
		Environment: network.environment,
		WorkingDir:  network.workingDir,
	}
	key := CatalogCacheKey(custom.BaseURL, apiKey, network.cacheEnvironment(site.OS))
	body, fetchErr := fetch(request)
	if fetchErr != nil {
		if errors.Is(fetchErr, errCatalogHelper) || errors.Is(fetchErr, core.ErrCodexCatalogInvalidURL) || core.CancellationOnlyError(fetchErr) {
			return fmt.Errorf("profile %s: %w", core.RustDebugString(profileID), fetchErr)
		}
		cached, ok := cache.Load(profileID, key)
		if !ok {
			return fmt.Errorf("profile %s: could not fetch the model catalog from %s and no cached copy is available: %w",
				core.RustDebugString(profileID), url, fetchErr)
		}
		slog.Warn("could not fetch the model catalog; using the last cached copy", "url", url, "error", fetchErr,
			"profile_id", profileID, "provider", provider.ID())
		body = []byte(cached)
	}
	catalog, err := core.CodexCatalogParse(body)
	if err != nil {
		return fmt.Errorf("profile %s: model catalog from %s: %w", core.RustDebugString(profileID), url, err)
	}
	if fetchErr == nil && utf8.Valid(body) {
		cache.Store(profileID, key, string(body))
	}
	if err := ApplyCatalogOverrides(profileID, profile.Home, &catalog); err != nil {
		return err
	}
	if err := StampGuardianReviewer(profileID, profile, &catalog); err != nil {
		return err
	}
	if err := os.MkdirAll(destination, 0o777); err != nil {
		return rustIOError(err)
	}
	if err := os.WriteFile(filepath.Join(destination, StagedCatalogFile), []byte(catalog.ToJSON()), 0o666); err != nil {
		return rustIOError(err)
	}
	return PointConfigAtCatalog(filepath.Join(destination, "config.toml"))
}

// ApplyCatalogOverrides refines the fetched catalog with the user's own
// `models.json`, when the profile home has one.
//
// A provider that serves OpenAI's plain model list gives Mjolnir only model
// ids, so the translated entries carry conservative defaults. The override
// file is how a user states what that provider actually supports: each entry
// is matched by `slug` and its fields are copied over the fetched entry, and a
// slug the provider did not list is added. Mjolnir writes the merged result
// over the staged `models.json`, so the user's own file never reaches Codex
// unmerged.
func ApplyCatalogOverrides(profileID string, home string, catalog *core.CodexCatalog) error {
	path := filepath.Join(home, StagedCatalogFile)
	bytes, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("read %s: %w", path, rustIOError(err))
	}
	overrides, err := core.ParseCodexShape(bytes)
	if err != nil {
		return fmt.Errorf("profile %s: model catalog overrides in %s: %w", core.RustDebugString(profileID), path, err)
	}
	core.MergeOverrides(catalog, &overrides)
	return nil
}

// StampGuardianReviewer records the Guardian reviewer choice on every
// catalog entry.
//
// Codex reads the reviewer from the session model's own catalog entry, so the
// override is stamped on all of them. The profile setting decides which model
// that is: the newest flash model by default, the session model itself when
// the setting is `session` (nothing is stamped, which is Codex's own
// fallback), or a named slug. A named slug the catalog does not list fails the
// launch, because stamping it would leave Codex silently reviewing with
// something else.
func StampGuardianReviewer(profileID string, profile *core.HarnessProfile, catalog *core.CodexCatalog) error {
	setting := core.GuardianReviewNewestFlash
	if profile.GuardianReviewModel != nil {
		setting = *profile.GuardianReviewModel
	}
	if setting == core.GuardianReviewSession {
		slog.Info(`guardian_review_model is "session"; Guardian reviews run on the session model`, "profile_id", profileID)
		return nil
	}
	if setting == core.GuardianReviewNewestFlash {
		if reviewer, ok := core.GuardianReviewModel(catalog.Slugs()); ok {
			core.StampReviewer(catalog, reviewer)
		} else {
			// With no small model to review with, Codex falls back to
			// reviewing with the session model, which still runs Guardian.
			slog.Info("the model catalog lists no flash model; Guardian reviews run on the session model", "profile_id", profileID)
		}
		return nil
	}
	slugs := catalog.Slugs()
	if !slices.Contains(slugs, setting) {
		return fmt.Errorf("profile %s: guardian_review_model %s is not in the provider's model catalog, which lists %s",
			core.RustDebugString(profileID), core.RustDebugString(setting), strings.Join(slugs, ", "))
	}
	core.StampReviewer(catalog, setting)
	return nil
}

// catalogKey is the top-level key a staged Codex `config.toml` uses to name
// its catalog.
const catalogKey = "model_catalog_json"

// PointConfigAtCatalog points a staged Codex `config.toml` at the staged
// catalog.
//
// The key is top-level in Codex's configuration, and TOML puts every
// top-level key before the first table header, so it is written into the root
// table. A profile may have written its own key — pointing at a catalog file
// of its own — so the staged copy replaces it rather than adding a second
// one, which would be a duplicate key Codex rejects outright. The replacement
// keeps the user's own decoration around the key. Only the staged copy
// changes; the profile's own `config.toml` is never written.
func PointConfigAtCatalog(path string) error {
	// Rust reads with `unwrap_or_default`: an unreadable file is an empty
	// document.
	existing, _ := os.ReadFile(path)
	if !utf8.Valid(existing) {
		existing = nil
	}
	document, err := core.TomlEditSetRootString(string(existing), catalogKey, StagedCatalogFile)
	if err != nil {
		return fmt.Errorf("parse staged Codex configuration %s: %w", path, err)
	}
	if err := os.WriteFile(path, []byte(document), 0o666); err != nil {
		return fmt.Errorf("point %s at the staged model catalog: %w", path, rustIOError(err))
	}
	return nil
}

// FetchCatalogOverHTTPS runs the daemon-local discovery probe.
func FetchCatalogOverHTTPS(request core.CodexCatalogRequest) ([]byte, error) {
	return onDedicatedThread(request.Fetch)
}

var errCatalogHelper = errors.New("could not run the target's Codex catalog helper")

// CatalogFetcher runs only the GET on the target. In-place Move keeps the
// old worker running, so it supplies a separately verified executable.
func (p WorkerFilePreparation) CatalogFetcher(executor core.CommandExecutor, backend *core.TargetsTargetLocator, workerRoot string) CatalogFetch {
	return func(catalog core.CodexCatalogRequest) ([]byte, error) {
		executable := launchfence.InstalledWorker(backend, workerRoot)
		if p.Kind == WorkerFilePreparationStageCandidate {
			executable = p.CatalogWorker
			if windows, ok := targets.WindowsTargetOf(backend); ok && !windows.Local() {
				runner := p.WindowsMemorySeedRunner
				if !runner.preparedFor(backend) {
					return nil, fmt.Errorf("%w: %w", errCatalogHelper, ErrWindowsWorkerNeedsPreparation)
				}
				executable = runner.executable
			}
			if executable == "" {
				return nil, fmt.Errorf("%w: missing prepared executable", errCatalogHelper)
			}
		}
		request, err := json.Marshal(catalog)
		if err != nil {
			return nil, fmt.Errorf("%w: encode request: %w", errCatalogHelper, err)
		}
		command := launchfence.Command(backend, executable, "fetch-codex-catalog").
			WithPurpose("fetch Codex model catalog").WithSensitiveStdin(request)
		command.SensitiveOutput = true
		output, err := executor.Execute(&command)
		if core.CancellationOnlyError(err) || executor.CancellationRequested() || executor.ShutdownInterrupted() {
			return nil, core.OperationCancelled("Codex catalog fetch cancelled")
		}
		if err != nil {
			return nil, errCatalogHelper
		}
		switch output.Status {
		case 0:
			return output.Stdout, nil
		case core.CodexCatalogInvalidURLExitCode:
			return nil, core.ErrCodexCatalogInvalidURL
		case core.CodexCatalogUnavailableExitCode:
			// Only this exit carries a safe provider diagnostic on stdout.
			return nil, errors.New(strings.TrimSpace(string(output.Stdout)))
		default:
			return nil, fmt.Errorf("%w (status %d)", errCatalogHelper, output.Status)
		}
	}
}
