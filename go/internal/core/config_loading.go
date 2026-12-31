// Port of mj-core/src/config/loading.rs.
//
// Instance names, configuration directories and atomic file writes.

package core

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync/atomic"
	"unicode/utf8"

	"github.com/BrokkAi/mjolnir/go/internal/l10n"
)

// ConfigVersion is the config.toml schema version this build reads and writes.
const ConfigVersion = 27

// ProductDir is the directory name under the platform configuration and data roots.
const ProductDir = "mjolnir"

// ConfigLoadError is configuration load context with metadata safe to report
// without the TOML input. Callers find it with errors.As.
//
//sumtype:decl
type ConfigLoadError interface {
	error
	isConfigLoadError()
	// SourceLocation is the 1-based line and column of the fault in the
	// file on disk, when one is known (Rust: `ConfigLoadError::location`).
	SourceLocation() *[2]int
}

// ConfigLoadErrorToml is a file that is not valid TOML. Location is the
// 1-based line and column of the fault, when the parser reports one.
type ConfigLoadErrorToml struct {
	Path     string
	Location *[2]int
	// Err is the parser's error, which names the source line and so may
	// hold a secret.
	Err error
}

// ConfigLoadErrorSchema is a file that is valid TOML and does not read as a
// configuration. Location is the 1-based line and column of the fault in the
// file on disk, when one is known.
type ConfigLoadErrorSchema struct {
	Path     string
	Location *[2]int
	// Err is the decoder's error, which may quote a value of the file and
	// so may hold a secret.
	Err error
}

// ConfigLoadErrorNewerSchema is a file a newer Mjolnir wrote.
type ConfigLoadErrorNewerSchema struct {
	Path    string
	Version uint32
}

func (*ConfigLoadErrorToml) isConfigLoadError()        {}
func (*ConfigLoadErrorSchema) isConfigLoadError()      {}
func (*ConfigLoadErrorNewerSchema) isConfigLoadError() {}

// Error is anyhow's alternate display: the context, then its cause.
func (e *ConfigLoadErrorToml) Error() string {
	return fmt.Sprintf("parse Mjolnir config %s: %v", e.Path, e.Err)
}

func (e *ConfigLoadErrorToml) Unwrap() error { return e.Err }

// Error is anyhow's alternate display: the context, then its cause.
func (e *ConfigLoadErrorSchema) Error() string {
	return fmt.Sprintf("parse Mjolnir config %s: %v", e.Path, e.Err)
}

func (e *ConfigLoadErrorSchema) Unwrap() error { return e.Err }

func (e *ConfigLoadErrorNewerSchema) Error() string {
	return fmt.Sprintf("%s was written by a newer Mjolnir (config version %d; this build supports %d). Update Mjolnir",
		e.Path, e.Version, ConfigVersion)
}

func (e *ConfigLoadErrorToml) SourceLocation() *[2]int      { return e.Location }
func (e *ConfigLoadErrorSchema) SourceLocation() *[2]int    { return e.Location }
func (*ConfigLoadErrorNewerSchema) SourceLocation() *[2]int { return nil }

// tomlLocation is the line and column (in characters) of the byte at start
// in contents.
func tomlLocation(contents string, start int) *[2]int {
	offset := min(start, len(contents))
	// Rust's floor_char_boundary.
	for offset > 0 && offset < len(contents) && contents[offset]&0xC0 == 0x80 {
		offset--
	}
	prefix := contents[:offset]
	line := strings.Count(prefix, "\n") + 1
	column := utf8.RuneCountInString(prefix[strings.LastIndexByte(prefix, '\n')+1:]) + 1
	return &[2]int{line, column}
}

// configTOMLError wraps a TOML error in ConfigLoadErrorToml, with the line
// and column of the byte the parser points at.
func configTOMLError(path, contents string, err error) error {
	var location *[2]int
	if start, ok := TOMLErrorOffset(err); ok {
		location = tomlLocation(contents, start)
	}
	return &ConfigLoadErrorToml{Path: path, Location: location, Err: err}
}

// configSchemaError wraps a decoding error in ConfigLoadErrorSchema.
// sourceForLocation is the file on disk when the document that was decoded
// is the one it holds, and nil otherwise; the location then stays unknown.
func configSchemaError(path string, sourceForLocation *string, err error) error {
	var location *[2]int
	if sourceForLocation != nil {
		if start, ok := schemaErrorOffset(*sourceForLocation, err); ok {
			location = tomlLocation(*sourceForLocation, start)
		}
	}
	return &ConfigLoadErrorSchema{Path: path, Location: location, Err: err}
}

// schemaErrorOffset is the byte offset in source of the value the decoder
// refused, when err can mean one value only.
//
// Rust's TOML deserializer reads the file itself, so its errors carry the
// span of the value that was wrong. The Go decoders read the document's JSON
// form through nested UnmarshalJSON methods, and a type error names its
// field from the nearest of those methods, not from the top of the file. So
// the value is found from what the error does say: the JSON kind that was
// read, and the field path it ends with. When exactly one value of the file
// fits both, that value is the one refused. When several fit, or the error
// is not a type error, the location is unknown rather than guessed.
func schemaErrorOffset(source string, err error) (int, bool) {
	var refused *json.UnmarshalTypeError
	if !errors.As(err, &refused) {
		return 0, false
	}
	// "number" is followed by the literal when it does not fit its type.
	kind, _, _ := strings.Cut(refused.Value, " ")
	document, parseErr := parseTOMLDocument(source)
	if parseErr != nil {
		return 0, false
	}
	var fits [][]any
	var walk func(value any, path []any, keys []string)
	walk = func(value any, path []any, keys []string) {
		named := strings.Join(keys, ".")
		if schemaValueKind(value) == kind &&
			(refused.Field == "" || named == refused.Field || strings.HasSuffix(named, "."+refused.Field)) {
			fits = append(fits, slices.Clone(path))
		}
		switch value := value.(type) {
		case map[string]any:
			for key, member := range value {
				walk(member, append(path, key), append(keys, key))
			}
		case []any:
			// A type error names the field of a sequence, never the place
			// of a member in it.
			for index, member := range value {
				walk(member, append(path, index), keys)
			}
		}
	}
	walk(document, nil, nil)
	if len(fits) != 1 {
		return 0, false
	}
	return tomlEditValueOffset(source, fits[0])
}

// schemaValueKind is the name encoding/json gives the JSON form of a decoded
// TOML value in a type error.
func schemaValueKind(value any) string {
	switch value.(type) {
	case string:
		return "string"
	case bool:
		return "bool"
	case int64, float64:
		return "number"
	case map[string]any:
		return "object"
	case []any:
		return "array"
	}
	return ""
}

// newerVersion is the config version in document when it is above this
// build's.
func newerVersion(document map[string]any) (uint32, bool) {
	version, ok := document["version"].(int64)
	if !ok || version <= ConfigVersion {
		return 0, false
	}
	if version > int64(^uint32(0)) {
		return ^uint32(0), true
	}
	return uint32(version), true
}

// NewerVersionOnDisk is the config version at path when it is above this
// build's. Read tolerantly: a missing or unreadable file never blocks a save.
func NewerVersionOnDisk(path string) (uint32, bool) {
	contents, err := ReadSharedFile(path)
	if err != nil {
		return 0, false
	}
	document, err := decodeTOMLDocument(string(contents))
	if err != nil {
		return 0, false
	}
	return newerVersion(document)
}

func rejectRemovedProfileOverrides(document map[string]any) error {
	profiles, ok := document["profiles"].(map[string]any)
	if !ok {
		return nil
	}
	for _, id := range sortedKeys(profiles) {
		profile, ok := profiles[id].(map[string]any)
		if !ok {
			continue
		}
		for _, key := range []string{"model", "reasoning_effort"} {
			if _, ok := profile[key]; ok {
				return fmt.Errorf("profile %s: `%s` is no longer supported; configure it in the harness home or change it per session with `/config`",
					debugString(id), key)
			}
		}
	}
	return nil
}

// removedHarnessKinds is the harness kinds an earlier release accepted in a
// profile's `kind`.
var removedHarnessKinds = [1]string{"mimo"}

// isRemovedHarnessProfile reports whether profile, a decoded
// [profiles.<id>] table, names a removed harness.
func isRemovedHarnessProfile(profile any) bool {
	table, ok := profile.(map[string]any)
	if !ok {
		return false
	}
	kind, ok := table["kind"].(string)
	if !ok {
		return false
	}
	for _, removed := range removedHarnessKinds {
		if kind == removed {
			return true
		}
	}
	return false
}

// dropRemovedHarnessProfiles takes out every profile whose harness this build
// no longer supports, and a legacy [review] profile pin naming one, returning
// the removed profile ids. Such a profile cannot start a session, so the file
// still loads without it and the next save leaves it out.
func dropRemovedHarnessProfiles(document map[string]any) []string {
	profiles, ok := document["profiles"].(map[string]any)
	if !ok {
		return nil
	}
	var removed []string
	for _, id := range sortedKeys(profiles) {
		if isRemovedHarnessProfile(profiles[id]) {
			removed = append(removed, id)
		}
	}
	for _, id := range removed {
		delete(profiles, id)
	}
	if review, ok := document["review"].(map[string]any); ok {
		if profile, ok := review["profile"].(string); ok && slices.Contains(removed, profile) {
			// Reviewers are load-balanced across enabled profiles, so an old
			// model and effort stay usable without the profile pin.
			delete(review, "profile")
		}
	}
	return removed
}

// hasLegacySubagentYoloChoices is whether document carried non-empty legacy
// `[subagents.yolo.*]` choices that this build drops on load.
func hasLegacySubagentYoloChoices(document map[string]any) bool {
	subagents, ok := document["subagents"].(map[string]any)
	if !ok {
		return false
	}
	yolo, ok := subagents["yolo"].(map[string]any)
	if !ok {
		return false
	}
	for _, key := range []string{"primary", "straightforward", "subtle", "oracle"} {
		switch value := yolo[key].(type) {
		case map[string]any:
			if len(value) > 0 {
				return true
			}
		case []map[string]any:
			if len(value) > 0 {
				return true
			}
		case []any:
			if len(value) > 0 {
				return true
			}
		}
	}
	return false
}

// EnvOverrideOS is Rust's env_override_os. Go environment values are strings,
// so it is EnvOverride.
func EnvOverrideOS(name string) (string, bool) { return EnvOverride(name) }

// EnvOverride reads a configuration override under its MJ_ name. Mjolnir
// shares no state or environment with hel installs; there is no legacy fallback.
func EnvOverride(name string) (string, bool) {
	return os.LookupEnv("MJ_" + name)
}

// InstanceEnv selects an isolated Mjolnir instance. An instance keeps its own
// configuration, database, daemon, and logs, so MJ_INSTANCE=dev never shares
// state with the default setup.
const InstanceEnv = "MJ_INSTANCE"

// instanceDir holds one isolated instance's files under the default
// configuration and data roots (<root>/mjolnir/instances/<name>).
const instanceDir = "instances"

// InstanceName is the trimmed instance name from InstanceEnv. Empty means no instance.
func InstanceName() (string, bool) {
	name, ok := EnvOverride("INSTANCE")
	if !ok {
		return "", false
	}
	trimmed := strings.TrimSpace(name)
	return trimmed, trimmed != ""
}

// MjCommand formats a suggested command for the current instance.
func MjCommand(arguments string) string {
	instance, _ := InstanceName()
	return MjCommandForInstance(instance, arguments)
}

// MjProfileOption keeps a leading dash in a profile ID from starting a new flag.
func MjProfileOption(id string) string {
	if strings.HasPrefix(id, "-") {
		return "--profile=" + id
	}
	return "--profile " + id
}

// MjCommandForInstance formats a command for a specific instance, such as
// the destination of a workspace export. ValidateID allows only ASCII letters, digits,
// '.', '-' and '_', so the instance name needs no shell quoting. The name is
// joined with '=' so one that begins with '-' parses as the option's value
// rather than as another flag.
func MjCommandForInstance(instance, arguments string) string {
	command := "mj"
	if instance != "" {
		command += " --instance=" + instance
	}
	if arguments != "" {
		command += " " + arguments
	}
	return command
}

// IsValidInstanceName reports whether name is safe to use as a single path
// segment under the instances directory.
func IsValidInstanceName(name string) bool {
	return ValidateID("instance", name) == nil
}

// ValidateInstanceEnv fails when InstanceEnv names something that cannot be an
// instance. Every shipped binary calls this during startup so a typo fails
// closed instead of silently using the default directories.
func ValidateInstanceEnv() error {
	if name, ok := InstanceName(); ok {
		return ValidateID("instance", name)
	}
	return nil
}

// SessionIndexEnv names the directory holding SessionWiki's index.
// SessionWiki reads it itself; Mjolnir only decides what it should say.
const SessionIndexEnv = "SESSIONWIKI_DATA"

var sessionIndexResolved atomic.Bool

// ApplyInstanceFlag records a --instance flag value for this process and the
// daemon and workers it spawns. The explicit flag wins over InstanceEnv.
// Callers run it during startup, before other goroutines read the environment.
func ApplyInstanceFlag(value *string) error {
	if value != nil {
		name := strings.TrimSpace(*value)
		if err := ValidateID("instance", name); err != nil {
			return err
		}
		if err := os.Setenv(InstanceEnv, name); err != nil {
			return fmt.Errorf("set %s: %w", InstanceEnv, err)
		}
	}
	if err := ValidateInstanceEnv(); err != nil {
		return err
	}
	// The data directory is settled by now, which is what the session index
	// location follows.
	existing, hasExisting := os.LookupEnv(SessionIndexEnv)
	override, hasOverride := dataDirOverride()
	instance, _ := InstanceName()
	if directory, ok := sessionIndexDirFor(optional(existing, hasExisting), optional(override, hasOverride),
		withInstanceDir(defaultDataDir(), instance)); ok {
		if err := os.Setenv(SessionIndexEnv, directory); err != nil {
			return fmt.Errorf("set %s: %w", SessionIndexEnv, err)
		}
	}
	sessionIndexResolved.Store(true)
	return nil
}

func optional(value string, ok bool) *string {
	if !ok {
		return nil
	}
	return &value
}

// sessionIndexDirFor says where this process's session index belongs, or
// false to leave the choice alone.
//
// Session indexing is always on, so a process running against an overridden
// data directory, such as every end-to-end test daemon, must not walk the
// user's real session stores or write the user's real index. Such a process
// gets its own index beside its own data. A named instance without a
// data-directory override keeps sharing the user's one index, and so does an
// override that names the directory this process would use anyway. An
// explicit SESSIONWIKI_DATA is always obeyed.
func sessionIndexDirFor(existing, dataDirOverride *string, defaultDataDir string) (string, bool) {
	if existing != nil || dataDirOverride == nil {
		return "", false
	}
	if samePath(*dataDirOverride, defaultDataDir) {
		return "", false
	}
	return DataLayoutAt(*dataDirOverride).SessionwikiDir(), true
}

// samePath compares paths by component, as Rust's PathBuf equality does: a
// trailing separator or repeated separators do not make two paths differ.
func samePath(a, b string) bool {
	return filepath.Clean(a) == filepath.Clean(b) && filepath.IsAbs(a) == filepath.IsAbs(b)
}

// SessionIndexDBPath resolves the SessionWiki database without creating or
// migrating its directory.
func SessionIndexDBPath() (string, error) {
	explicit, hasExplicit := os.LookupEnv(SessionIndexEnv)
	override, hasOverride := dataDirOverride()
	instance, _ := InstanceName()
	defaultDir := withInstanceDir(defaultDataDir(), instance)
	directory := ""
	switch {
	case hasExplicit:
		directory = ResolveParentSteps(explicit)
	default:
		if dir, ok := sessionIndexDirFor(nil, optional(override, hasOverride), defaultDir); ok {
			directory = dir
		} else if root, ok := userDataDir(); ok {
			directory = filepath.Join(root, "sessionwiki")
		} else {
			return "", errors.New("cannot determine SessionWiki data directory")
		}
	}
	return filepath.Join(directory, "index.db"), nil
}

// userDataDir is the platform's per-user data directory (Rust's
// dirs::data_dir): the roaming application data on Windows, and the same
// directory as userDataLocalDir elsewhere.
func userDataDir() (string, bool) {
	if runtime.GOOS == "windows" {
		if dir := os.Getenv("APPDATA"); dir != "" {
			return dir, true
		}
		return "", false
	}
	return userDataLocalDir()
}

// SessionIndexIsResolved reports whether process startup has chosen where the
// session index lives. Only ApplyInstanceFlag sets this, and only a real
// Mjolnir binary runs it.
func SessionIndexIsResolved() bool { return sessionIndexResolved.Load() }

// withInstanceDir nests base under the instances directory when an instance is
// selected. A name that fails validation falls back to base; startup
// validation rejects it first, so this only guards future callers that skip
// that check.
func withInstanceDir(base, instance string) string {
	if instance != "" && IsValidInstanceName(instance) {
		return filepath.Join(base, instanceDir, instance)
	}
	return base
}

// configDir is the directory holding config.toml. Only CurrentConfigLayout
// calls it; every path under it is built by ConfigLayout.
func configDir() string {
	instance, _ := InstanceName()
	return configDirFor(instance)
}

// configDirFor is configDir for the named instance ("" is the default one);
// an explicit MJ_CONFIG_DIR still wins.
func configDirFor(instance string) string {
	if path, ok := EnvOverride("CONFIG_DIR"); ok {
		return ResolveParentSteps(path)
	}
	root, err := os.UserConfigDir()
	if err != nil {
		root = ".config"
	}
	return withInstanceDir(filepath.Join(ResolveParentSteps(root), ProductDir), instance)
}

// ConfigPathForInstance is the path of config.toml of the named instance, as
// ConfigPath is for the one this process runs for. A command line that has
// not applied its --instance flag yet asks it where to read the language.
func ConfigPathForInstance(instance string) string {
	return ConfigLayout{root: configDirFor(strings.TrimSpace(instance))}.ConfigTOML()
}

// ConfigPath is the path of config.toml.
func ConfigPath() string { return CurrentConfigLayout().ConfigTOML() }

// dataDir is the directory holding the database, sessions and logs. Only
// CurrentDataLayout calls it; every path under it is built by DataLayout.
func dataDir() string {
	if path, ok := dataDirOverride(); ok {
		return path
	}
	instance, _ := InstanceName()
	return withInstanceDir(defaultDataDir(), instance)
}

// dataDirOverride is MJ_DATA_DIR, with its `..` resolved as the system
// resolves it (ResolveParentSteps), so the paths built under it name the
// directory the system reaches.
func dataDirOverride() (string, bool) {
	path, ok := EnvOverride("DATA_DIR")
	if !ok {
		return "", false
	}
	return ResolveParentSteps(path), true
}

// defaultDataDir is the default instance's data directory: no instance, no override.
func defaultDataDir() string {
	root, ok := userDataLocalDir()
	if !ok {
		root = filepath.Join(".local", "share")
	}
	return filepath.Join(root, ProductDir)
}

// userDataLocalDir is the platform's per-user local data directory: the XDG
// data home on Unix, Application Support on macOS and LocalAppData on Windows.
func userDataLocalDir() (string, bool) {
	switch runtime.GOOS {
	case "windows":
		if dir := os.Getenv("LocalAppData"); dir != "" {
			return dir, true
		}
		return "", false
	case "darwin", "ios":
		home, err := os.UserHomeDir()
		if err != nil {
			return "", false
		}
		return filepath.Join(ResolveParentSteps(home), "Library", "Application Support"), true
	default:
		if dir := os.Getenv("XDG_DATA_HOME"); filepath.IsAbs(dir) {
			return ResolveParentSteps(dir), true
		}
		home, err := os.UserHomeDir()
		if err != nil {
			return "", false
		}
		return filepath.Join(ResolveParentSteps(home), ".local", "share"), true
	}
}

// EnsureMayControlStore refuses to let a development build own the default
// instance's store.
//
// This is the one decision behind every step that would take the default
// instance over: starting its daemon, replacing or stopping a running one,
// and opening its database as the writer, which migrates it. A development
// build may still read the default instance through its running daemon.
// Development builds are the ones run from a Go build or test directory; an
// installed mj lives elsewhere. action names the refused step.
func EnsureMayControlStore(store, action string) error {
	if buildDir, ok := protectedStoreBuild(store); ok {
		return fmt.Errorf("refusing to %s: this is a development build from %s and %s is the "+
			"default Mjolnir instance, which holds live sessions. Development builds may "+
			"read the default instance but never start, replace, stop, or migrate it. "+
			"Test this build in an isolated instance with `--instance <name>`.",
			action, buildDir, store)
	}
	return nil
}

func protectedStoreBuild(store string) (string, bool) {
	executable, err := os.Executable()
	if err != nil {
		return "", false
	}
	return developmentBuildControllingDefaultStore(executable, store, defaultDataDir())
}

// developmentBuildControllingDefaultStore is the pure form of
// EnsureMayControlStore: the development build directory holding executable,
// when store is the default instance's data directory.
func developmentBuildControllingDefaultStore(executable, store, defaultStore string) (string, bool) {
	if !sameStore(store, defaultStore) {
		return "", false
	}
	return developmentBuildDir(executable)
}

func sameStore(store, defaultStore string) bool {
	canonicalStore, errStore := Canonicalize(store)
	canonicalDefault, errDefault := Canonicalize(defaultStore)
	if errStore == nil && errDefault == nil {
		return canonicalStore == canonicalDefault
	}
	return samePath(store, defaultStore)
}

// developmentBuildMarker marks a directory that development builds of the Go
// port are written to (go/bin, created by the build script), playing the role
// Cargo's .fingerprint directory plays for the Rust build.
const developmentBuildMarker = ".mj-development-build"

// developmentBuildDir is the development build directory holding executable,
// directly or one level down. `go test` and `go run` executables live in a
// temporary go-build directory, which also counts. A path that no longer
// names a file, such as a Linux /proc/self/exe target ending in " (deleted)"
// after a rebuild, is judged by its directory.
func developmentBuildDir(executable string) (string, bool) {
	directory := filepath.Dir(executable)
	for range 2 {
		if info, err := os.Stat(filepath.Join(directory, developmentBuildMarker)); err == nil && info.IsDir() {
			return directory, true
		}
		if info, err := os.Stat(filepath.Join(directory, ".fingerprint")); err == nil && info.IsDir() {
			return directory, true
		}
		if strings.HasPrefix(filepath.Base(directory), "go-build") {
			return directory, true
		}
		directory = filepath.Dir(directory)
	}
	return "", false
}

// IsDevelopmentBuild is whether this executable is a development build: one
// run from a Go build or test directory, where Rust's `cfg!(debug_assertions)`
// names the builds a developer runs from Cargo's target directory. An
// installed mj lives elsewhere. Startup update checks leave a development
// build alone, which its developer upgrades by building it again.
func IsDevelopmentBuild() bool {
	executable, err := os.Executable()
	if err != nil {
		return false
	}
	_, development := developmentBuildDir(executable)
	return development
}

// InstanceIdentity is stamped on every worker and container this store's
// daemon creates, so a recovery scan can tell a worker it does not own. It is
// read from `<data_dir>/instance-identity` once, by EnsureInstanceIdentityAt,
// while the daemon holds the controller lock, and handed from there to the
// code that stamps or filters ownership.
type InstanceIdentity string

func (i InstanceIdentity) String() string { return string(i) }

// LegacyInstanceIdentityFor is the ownership identity an existing store used
// before it kept one in `instance-identity`: a valid --instance name, else the
// first 16 hex characters of SHA-256 of the data directory path. It seeds the
// file for a store that already has workers, so those workers stay owned, and
// names the host-local ControlMaster directory, which must not follow a moved
// store. An empty instance means none.
func LegacyInstanceIdentityFor(instance, dataDir string) string {
	if instance != "" && IsValidInstanceName(instance) {
		return instance
	}
	digest := sha256.Sum256([]byte(dataDir))
	return LowerHex(digest[:])[:16]
}

// EnsureInstanceIdentityAt reads the ownership identity stored in dataDir,
// creating it on first use.
//
// The caller holds the controller lock, so nothing else writes the file. An
// existing file must hold a valid identifier; a corrupt or unreadable one is
// an error naming the file, because a silent replacement would orphan every
// worker stamped with the old value. When the file is absent the seed is the
// instance name if one is set; otherwise LegacyInstanceIdentityFor if
// `mj.sqlite3` or `workers/` already exists (an existing store upgrading in
// place keeps its workers owned); otherwise 16 random lowercase hex
// characters.
//
// Existing container-native stores keep the identity they share today
// because they are seeded with the old hash of the in-container data path. A
// copied data directory carries the same identity; the store fence is what
// keeps two daemons with one identity from running at once. An empty
// instance means none.
func EnsureInstanceIdentityAt(instance, dataDir string) (InstanceIdentity, error) {
	layout := DataLayoutAt(dataDir)
	path := layout.InstanceIdentity()
	body, err := os.ReadFile(path)
	switch {
	case err == nil:
		text := ""
		if utf8.Valid(body) {
			text = strings.TrimSpace(string(body))
		}
		if !utf8.Valid(body) || ValidateID("instance identity", text) != nil {
			return "", fmt.Errorf("%s does not hold a valid instance identity; "+
				"restore it from a copy of this store or delete it only if no workers "+
				"were started under this data directory", path)
		}
		return InstanceIdentity(text), nil
	case errors.Is(err, os.ErrNotExist):
	default:
		return "", fmt.Errorf("read %s: %w", path, err)
	}
	var seed string
	if instance != "" && IsValidInstanceName(instance) {
		seed = instance
	} else if pathExists(layout.Database()) || pathExists(layout.WorkersDir()) {
		seed = LegacyInstanceIdentityFor("", dataDir)
	} else {
		var random [8]byte
		if _, err := rand.Read(random[:]); err != nil {
			return "", fmt.Errorf("generate instance identity: %w", err)
		}
		seed = LowerHex(random[:])
	}
	if err := AtomicWrite(path, []byte(seed)); err != nil {
		return "", fmt.Errorf("write %s: %w", path, err)
	}
	return InstanceIdentity(seed), nil
}

// pathExists is Rust's Path::exists: the path names something, following
// symbolic links; any error is false.
func pathExists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

// UniqueConfigID is the first available configuration identifier, retaining
// a readable base.
func UniqueConfigID[K ~string, T any](entries map[K]T, base string) string {
	if _, taken := entries[K(base)]; !taken {
		return base
	}
	for number := 2; ; number++ {
		suffix := fmt.Sprintf("-%d", number)
		// Configuration identifiers are ASCII and limited to 64 bytes.
		prefix := []rune(base)
		if len(prefix) > 64-len(suffix) {
			prefix = prefix[:64-len(suffix)]
		}
		candidate := string(prefix) + suffix
		if _, taken := entries[K(candidate)]; !taken {
			return candidate
		}
	}
}

// ValidateID checks a configuration identifier of the given kind.
func ValidateID(kind, id string) error {
	valid := id != "" && len(id) <= 64 && id != "." && id != ".."
	for i := 0; valid && i < len(id); i++ {
		b := id[i]
		valid = b >= 'a' && b <= 'z' || b >= 'A' && b <= 'Z' || b >= '0' && b <= '9' ||
			b == '-' || b == '_' || b == '.'
	}
	if !valid {
		return l10n.NewError("invalid %s id %s; use 1-64 ASCII letters, digits, '.', '-' or '_'", kind, debugString(id))
	}
	return nil
}

// ValidateRelativeDestination checks a destination inside a session workspace.
func ValidateRelativeDestination(path string) error {
	if path == "" || filepath.IsAbs(path) {
		return l10n.NewError("destination must be a non-empty relative path")
	}
	if filepath.VolumeName(path) != "" || isSeparator(rune(path[0])) {
		return l10n.NewError("destination must not be absolute")
	}
	for i, component := range strings.FieldsFunc(path, isSeparator) {
		switch component {
		case ".":
			// Like Rust's Path::components, only a leading "." is a component;
			// interior ones are dropped.
			if i == 0 {
				return l10n.NewError("destination must not contain '.'")
			}
		case "..":
			return l10n.NewError("destination must not contain '..'")
		}
	}
	return nil
}

func isSeparator(r rune) bool { return os.IsPathSeparator(uint8(r)) && r < 0x80 }

// AtomicWrite atomically replaces a private file and creates missing
// parents. On Windows the file requires a volume with persistent ACLs.
func AtomicWrite(path string, body []byte) error {
	return atomicWriteWithParent(path, body, true, CreateOwnerOnlyFile)
}

// AtomicWriteExisting is AtomicWrite for a private file in an existing directory.
//
// Worker state lives inside a directory that session teardown deletes out
// from under the running daemon. Recreating it here would resurrect a closed
// session's relay state, so a vanished parent must be an error instead.
func AtomicWriteExisting(path string, body []byte) error {
	return atomicWriteWithParent(path, body, false, CreateOwnerOnlyFile)
}

// AtomicWriteOrdinaryExisting publishes non-secret metadata in an existing
// directory. On Windows it inherits directory permissions and works on volumes
// without persistent ACLs. Unix files still use mode 0600.
func AtomicWriteOrdinaryExisting(path string, body []byte) error {
	return atomicWriteWithParent(path, body, false, createOrdinaryFile)
}

func createOrdinaryFile(path string) (*os.File, error) {
	return os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
}

// SyncDirectory makes a rename or new entry in path durable. Directory fsync
// is only available on Unix; Windows cannot open a directory handle this way.
func SyncDirectory(path string) error {
	if runtime.GOOS == "windows" {
		return nil
	}
	directory, err := openSyncDirectory(path)
	if err == nil {
		err = directory.Sync()
		directory.Close() //nolint:errcheck // read-only handle
	}
	if err != nil {
		return fmt.Errorf("sync directory %s: %w", path, err)
	}
	return nil
}

// CreateOwnerOnlyDirectory creates a private directory and any missing
// parents. Existing directories keep their permissions.
func CreateOwnerOnlyDirectory(directory string) error {
	if err := createDirectories(directory, 0o700); err != nil {
		return fmt.Errorf("create %s: %w", directory, err)
	}
	return nil
}

func atomicWriteWithParent(path string, body []byte, createParent bool, create func(string) (*os.File, error)) error {
	parent := filepath.Dir(path)
	if createParent {
		if err := createDirectories(parent, 0o777); err != nil {
			return fmt.Errorf("create %s: %w", parent, err)
		}
	} else if info, err := os.Stat(parent); err != nil || !info.IsDir() {
		return fmt.Errorf("directory %s is missing", parent)
	}
	temporary, err := stageReplacementWith(path, body, LeftoverScratch, create)
	if err != nil {
		return err
	}
	if err := replaceFile(temporary, path); err != nil {
		RemoveLeftover(temporary, LeftoverScratch)
		return fmt.Errorf("replace %s with %s: %w", path, temporary, err)
	}
	return SyncDirectory(parent)
}

// stageReplacement writes body to a new private temporary file beside path and
// flushes it to disk, and returns the temporary's name for the caller to rename
// over path or to remove. A failed stage removes its own temporary file; leftover
// says how loudly a failed removal is reported.
func stageReplacement(path string, body []byte, leftover Leftover) (string, error) {
	return stageReplacementWith(path, body, leftover, CreateOwnerOnlyFile)
}

func stageReplacementWith(path string, body []byte, leftover Leftover, create func(string) (*os.File, error)) (string, error) {
	parent := filepath.Dir(path)
	var random [8]byte
	if _, err := rand.Read(random[:]); err != nil {
		return "", fmt.Errorf("generate temporary filename: %w", err)
	}
	name := filepath.Base(path)
	if name == "." || name == string(filepath.Separator) {
		name = "hel"
	}
	temporary := filepath.Join(parent, fmt.Sprintf(".%s.%d.%016x.tmp", name, os.Getpid(), binary.LittleEndian.Uint64(random[:])))

	err := func() error {
		file, err := create(temporary)
		if err != nil {
			return fmt.Errorf("create %s: %w", temporary, err)
		}
		if runtime.GOOS != "windows" {
			if err := file.Chmod(0o600); err != nil {
				file.Close() //nolint:errcheck // already failing; the earlier error is reported
				return fmt.Errorf("chmod %s: %w", temporary, err)
			}
		}
		if _, err := file.Write(body); err != nil {
			file.Close() //nolint:errcheck // already failing; the earlier error is reported
			return fmt.Errorf("write %s: %w", temporary, err)
		}
		if err := file.Sync(); err != nil {
			file.Close() //nolint:errcheck // already failing; the earlier error is reported
			return fmt.Errorf("sync %s: %w", temporary, err)
		}
		if err := file.Close(); err != nil {
			return fmt.Errorf("write %s: %w", temporary, err)
		}
		return nil
	}()
	if err != nil {
		RemoveLeftover(temporary, leftover)
		return "", err
	}
	return temporary, nil
}

// decodeTOMLDocument parses a TOML document into generic values (Rust's
// `text.parse::<toml::Value>()` on a whole file).
func decodeTOMLDocument(text string) (map[string]any, error) {
	var document map[string]any
	if _, err := DecodeTOML(text, &document); err != nil {
		return nil, err
	}
	if document == nil {
		document = map[string]any{}
	}
	return document, nil
}

func NamedInstanceDataLayout(name string) (DataLayout, error) {
	if err := ValidateID("instance", name); err != nil {
		return DataLayout{}, err
	}
	return DataLayoutAt(filepath.Join(defaultDataDir(), instanceDir, name)), nil
}

// ResolveStoreRoot resolves symbolic links and Windows junctions through the
// deepest existing ancestor of path while keeping any non-existent trailing
// components, refusing dangling links.
func ResolveStoreRoot(path string) (string, error) {
	abs, err := filepath.Abs(ResolveParentSteps(path))
	if err != nil {
		return "", err
	}
	tail := ""
	for cur := abs; ; cur = filepath.Dir(cur) {
		resolved, err := EvalSymlinks(cur)
		if err == nil {
			if tail == "" {
				return resolved, nil
			}
			return filepath.Join(resolved, tail), nil
		}
		if !os.IsNotExist(err) || filepath.Dir(cur) == cur {
			return "", err
		}
		if _, lerr := os.Lstat(cur); lerr == nil {
			return "", fmt.Errorf("%s is a dangling symbolic link", cur)
		} else if !os.IsNotExist(lerr) {
			return "", lerr
		}
		if tail == "" {
			tail = filepath.Base(cur)
		} else {
			tail = filepath.Join(filepath.Base(cur), tail)
		}
	}
}

func canonicalStorePrefix(path string) (string, error) {
	resolved, err := ResolveStoreRoot(path)
	if err != nil {
		return "", err
	}
	if runtime.GOOS == "windows" || runtime.GOOS == "darwin" {
		resolved = strings.ToLower(resolved)
	}
	return resolved, nil
}

func SameOrOverlappingStoreDirs(sourceRoot, destRoot string) error {
	src, err := canonicalStorePrefix(sourceRoot)
	if err != nil {
		return err
	}
	dst, err := canonicalStorePrefix(destRoot)
	if err != nil {
		return err
	}
	if IsWithin(src, dst) {
		return fmt.Errorf("destination %s contains the source store", destRoot)
	}
	if IsWithin(dst, src) {
		instances := filepath.Join(src, instanceDir)
		if filepath.Dir(dst) != instances {
			return fmt.Errorf("destination %s lies inside the source store %s", destRoot, sourceRoot)
		}
	}
	return nil
}
