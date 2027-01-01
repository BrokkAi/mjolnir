// Port of mj-core/src/harness_runtime.rs.

// Exact harness versions used by Mjolnir-managed installations.
//
// Installation lives in `brokk-mj-harness-install` (Go package
// harnessinstall). This module holds shared pin metadata and managed-install
// paths and manifests so the controller and worker agree on installations.

package core

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"go.yaml.in/yaml/v4"

	"github.com/BrokkAi/mjolnir/go/internal/l10n"
)

const (
	ManifestFile = "mj-harness.json"
	// BakedHarnessRoot is where a session image keeps its baked harnesses
	// and Node.js runtime.
	BakedHarnessRoot      = "/opt/mj-harnesses"
	BakedNodeManifestFile = "mj-node.json"
	LeaseFile             = ".lease"
	CodexCLIEntrypoint    = "node_modules/.bin/codex"
	managedRuntimesDir    = "mjolnir"
	managedHarnessesDir   = "harnesses"
	managedNodeDir        = "node"
)

// NodeVersion is the exact Node.js release Mjolnir installs when the target
// has no compatible runtime. Keep this in lockstep with
// `go/internal/harnessinstall/assets/node/runtime.json`.
const NodeVersion = "24.24.0"

// NodeMinimumVersion is the oldest Node.js a Node-using harness runs on.
const NodeMinimumVersion = "22.0.0"

// DshACPMinimumNodeVersion is the oldest Node.js dsh-acp's npm package
// supports.
const DshACPMinimumNodeVersion = "24.9.0"

// MiseVersion: keep in lockstep with
// `go/internal/harnessinstall/assets/mise/runtime.json`. Linux binary and Windows ZIP hashes:
// https://github.com/jdx/mise/releases/download/v2026.12.8/SHASUMS256.txt
const MiseVersion = "2026.12.8"

// ManagedHarnessManifest is the install receipt written by the worker and
// checked by managed clients. Serialized with deny_unknown_fields.
type ManagedHarnessManifest struct {
	schema    uint32
	harness   HarnessKind
	installID string
}

type managedHarnessManifestWire struct {
	Schema    *uint32      `json:"schema"`
	Harness   *HarnessKind `json:"harness"`
	InstallID *string      `json:"install_id"`
}

func (m ManagedHarnessManifest) MarshalJSON() ([]byte, error) {
	return json.Marshal(managedHarnessManifestWire{Schema: &m.schema, Harness: &m.harness, InstallID: &m.installID})
}

func (m *ManagedHarnessManifest) UnmarshalJSON(data []byte) error {
	var wire managedHarnessManifestWire
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&wire); err != nil {
		return err
	}
	if wire.Schema == nil || wire.Harness == nil || wire.InstallID == nil {
		return fmt.Errorf("missing field in managed harness manifest")
	}
	*m = ManagedHarnessManifest{schema: *wire.Schema, harness: *wire.Harness, installID: *wire.InstallID}
	return nil
}

func ManagedHarnessManifestForHarness(harness HarnessKind) ManagedHarnessManifest {
	return ManagedHarnessManifestForInstall(harness, Pin(harness).InstallID)
}

func ManagedHarnessManifestForInstall(harness HarnessKind, installID string) ManagedHarnessManifest {
	return ManagedHarnessManifest{schema: 1, harness: harness, installID: installID}
}

// LookupEnvironment returns the value a child process receives. On Windows,
// duplicate case-insensitive names use the lexicographically last spelling,
// matching the sorted environment passed to process creation.
func LookupEnvironment(environment map[string]string, name string) (string, bool) {
	_, value, found := LookupEnvironmentKey(environment, name)
	return value, found
}

// LookupEnvironmentKey also reports the spelling selected from the map.
func LookupEnvironmentKey(environment map[string]string, name string) (string, string, bool) {
	target := SshHostOsPosix
	if runtime.GOOS == "windows" {
		target = SshHostOsWindows
	}
	return LookupEnvironmentKeyForTarget(environment, name, target)
}

// LookupEnvironmentForTarget looks up a key using the target OS.
func LookupEnvironmentForTarget(environment map[string]string, name string, target SshHostOs) (string, bool) {
	_, value, found := LookupEnvironmentKeyForTarget(environment, name, target)
	return value, found
}

// LookupEnvironmentKeyForTarget applies the target OS's environment rules.
func LookupEnvironmentKeyForTarget[V any](environment map[string]V, name string, target SshHostOs) (string, V, bool) {
	if !target.IsWindows() {
		value, ok := environment[name]
		return name, value, ok
	}
	var selected string
	var value V
	var found bool
	for key, candidate := range environment {
		if strings.EqualFold(key, name) && (!found || key > selected) {
			selected, value, found = key, candidate, true
		}
	}
	return selected, value, found
}

// SetEnvironmentForTarget replaces every matching key with the caller's spelling.
func SetEnvironmentForTarget(environment map[string]string, name, value string, target SshHostOs) {
	RemoveEnvironmentForTarget(environment, name, target)
	environment[name] = value
}

// RemoveEnvironmentForTarget removes every matching key under target OS rules.
func RemoveEnvironmentForTarget(environment map[string]string, name string, target SshHostOs) {
	if !target.IsWindows() {
		delete(environment, name)
		return
	}
	for key := range environment {
		if strings.EqualFold(key, name) {
			delete(environment, key)
		}
	}
}

// ApplyEnvironmentForTarget lays overrides over environment, replacing every
// spelling of each name. The spellings are applied in order, so when overrides
// itself holds several of one name the last one wins, as LookupEnvironment
// reads it.
func ApplyEnvironmentForTarget(environment, overrides map[string]string, target SshHostOs) {
	for _, name := range slices.Sorted(maps.Keys(overrides)) {
		SetEnvironmentForTarget(environment, name, overrides[name], target)
	}
}

// LayerEnvironmentForTarget is the process environment ambient, a list such as
// os.Environ returns, with layers applied over it in order. A repeated name in
// ambient takes its last entry, as starting a process does. The result holds
// one spelling of each name.
func LayerEnvironmentForTarget(ambient []string, target SshHostOs, layers ...map[string]string) map[string]string {
	environment := make(map[string]string, len(ambient))
	for _, entry := range ambient {
		if name, value, ok := cutEnvironmentEntry(entry); ok {
			SetEnvironmentForTarget(environment, name, value, target)
		}
	}
	for _, layer := range layers {
		ApplyEnvironmentForTarget(environment, layer, target)
	}
	return environment
}

// ChildEnvironmentForTarget is a child's environment list: the entries of
// inherited that are neither set nor removed, then set in name order. A name
// that is both set and removed is removed. The list is never nil, so an empty
// one makes exec.Cmd inherit nothing.
func ChildEnvironmentForTarget(inherited []string, set map[string]string, remove []string, target SshHostOs) []string {
	layer := make(map[string]string, len(set))
	ApplyEnvironmentForTarget(layer, set, target)
	removed := make(map[string]string, len(remove))
	for _, name := range remove {
		RemoveEnvironmentForTarget(layer, name, target)
		removed[name] = ""
	}
	list := make([]string, 0, len(inherited)+len(layer))
	for _, entry := range inherited {
		name, _, _ := cutEnvironmentEntry(entry)
		_, isSet := LookupEnvironmentForTarget(layer, name, target)
		_, isRemoved := LookupEnvironmentForTarget(removed, name, target)
		if !isSet && !isRemoved {
			list = append(list, entry)
		}
	}
	for _, name := range slices.Sorted(maps.Keys(layer)) {
		list = append(list, name+"="+layer[name])
	}
	return list
}

// cutEnvironmentEntry splits an environment list's entry. A name may start
// with "=", as Windows' drive directories do ("=C:=C:\work"), so the separator
// is the first "=" after the first character. An entry without one is all name.
func cutEnvironmentEntry(entry string) (name, value string, ok bool) {
	start := min(1, len(entry))
	name, value, ok = strings.Cut(entry[start:], "=")
	return entry[:start] + name, value, ok
}

// SplitPathListForTarget is the entries of a PATH-like list, the empty ones
// included; an empty list is one empty entry. On Windows a double quote starts
// or ends a run that may hold semicolons, and is itself dropped, as
// filepath.SplitList reads it.
func SplitPathListForTarget(path string, target SshHostOs) []string {
	if !target.IsWindows() {
		return strings.Split(path, ":")
	}
	var entries []string
	var current strings.Builder
	quoted := false
	for _, character := range []byte(path) {
		switch {
		case character == '"':
			quoted = !quoted
		case character == ';' && !quoted:
			entries = append(entries, current.String())
			current.Reset()
		default:
			current.WriteByte(character)
		}
	}
	return append(entries, current.String())
}

// JoinPathListForTarget is the list SplitPathListForTarget reads back as
// entries. Windows quotes an entry that holds a semicolon, and only that one:
// some Windows searches take the quotes as part of the directory's name. An
// entry no list can hold is refused.
func JoinPathListForTarget(entries []string, target SshHostOs) (string, error) {
	if !target.IsWindows() {
		for _, entry := range entries {
			if strings.Contains(entry, ":") {
				return "", errors.New("path segment contains separator `:`")
			}
		}
		return strings.Join(entries, ":"), nil
	}
	quoted := make([]string, len(entries))
	for index, entry := range entries {
		if strings.Contains(entry, `"`) {
			return "", errors.New("path segment contains quote")
		}
		if strings.Contains(entry, ";") {
			entry = `"` + entry + `"`
		}
		quoted[index] = entry
	}
	return strings.Join(quoted, ";"), nil
}

// LookPathIn is the program a bare name runs as when path is the PATH to
// search, on this machine. An empty entry is the current directory.
func LookPathIn(program, path string) (string, bool) {
	for _, directory := range filepath.SplitList(path) {
		if directory == "" {
			directory = "."
		}
		if resolved, err := exec.LookPath(filepath.Join(directory, program)); err == nil {
			return resolved, true
		}
	}
	return "", false
}

// ManagedHarnessCacheRoot resolves the shared managed-harness cache root from
// the target environment.
//
// On Windows the base is LocalAppData; elsewhere a non-empty XDG_CACHE_HOME
// takes precedence over HOME/.cache. The base must be absolute.
func ManagedHarnessCacheRoot(environment map[string]string) (string, error) {
	base, err := managedCacheBase(environment)
	if err != nil {
		return "", err
	}
	return filepath.Join(base, managedHarnessesDir), nil
}

// ManagedNodeCacheRoot resolves the cache directory that holds Mjolnir's
// pinned Node.js releases.
func ManagedNodeCacheRoot(environment map[string]string) (string, error) {
	base, err := managedCacheBase(environment)
	if err != nil {
		return "", err
	}
	return filepath.Join(base, managedNodeDir), nil
}

// WindowsHarnessStoragePaths names the launch's temporary directory and
// managed caches. Unknown login values are resolved by the SSH probe.
func WindowsHarnessStoragePaths(environment map[string]string) []string {
	paths := []string{windowsTemporaryPath(environment)}
	base, set := LookupEnvironmentForTarget(environment, "LocalAppData", SshHostOsWindows)
	if !set {
		base = windowsStorageLoginPrefix + "LOCALAPPDATA"
	} else if !IsAbsoluteForSSH(SshHostOsWindows, base) {
		return paths
	}
	root := JoinForSSH(SshHostOsWindows, base, managedRuntimesDir)
	return append(paths, JoinForSSH(SshHostOsWindows, root, managedHarnessesDir), JoinForSSH(SshHostOsWindows, root, managedNodeDir))
}

func managedCacheBase(environment map[string]string) (string, error) {
	if runtime.GOOS == "windows" {
		base, _ := LookupEnvironment(environment, "LocalAppData")
		if !filepath.IsAbs(base) {
			return "", fmt.Errorf("managed harness cache needs an absolute LocalAppData: %s", base)
		}
		return filepath.Join(base, managedRuntimesDir), nil
	}
	return legacyManagedCacheBase(environment)
}

// SpeechRuntimeCacheRoot keeps speech installations at their original cache location.
func SpeechRuntimeCacheRoot(environment map[string]string) (string, error) {
	base, err := legacyManagedCacheBase(environment)
	if err != nil {
		return "", err
	}
	return filepath.Join(base, "speech"), nil
}

func legacyManagedCacheBase(environment map[string]string) (string, error) {
	home, _ := LookupEnvironment(environment, "HOME")
	base, _ := LookupEnvironment(environment, "XDG_CACHE_HOME")
	if base == "" {
		if home == "" {
			return "", errors.New("managed harness installation needs HOME or XDG_CACHE_HOME")
		}
		base = filepath.Join(LocalDirectory(home), ".cache")
	} else {
		base = LocalDirectory(base)
	}
	if !filepath.IsAbs(base) {
		return "", fmt.Errorf("managed harness cache root must be absolute: %s", base)
	}
	return filepath.Join(base, managedRuntimesDir), nil
}

// BakedNodeManifest is the receipt a baked Node.js runtime carries.
type BakedNodeManifest struct {
	Schema  uint32 `json:"schema"`
	Version string `json:"version"`
}

// BakedNodeManifestCurrent is the receipt for the pinned Node.js runtime.
func BakedNodeManifestCurrent() BakedNodeManifest {
	return BakedNodeManifest{Schema: 1, Version: NodeVersion}
}

// BakedNodeManifestMatches checks that path carries the baked Node.js receipt
// for version. A missing or unreadable receipt does not match; an I/O error
// other than a missing file is an error.
func BakedNodeManifestMatches(path, version string) (bool, error) {
	file := filepath.Join(path, BakedNodeManifestFile)
	body, err := os.ReadFile(file)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("read %s: %w", file, err)
	}
	var manifest BakedNodeManifest
	decoder := json.NewDecoder(bytes.NewReader(body))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&manifest); err != nil || decoder.More() {
		return false, nil
	}
	var fields map[string]json.RawMessage
	if json.Unmarshal(body, &fields) != nil || fields["schema"] == nil || fields["version"] == nil {
		return false, nil
	}
	return manifest.Schema == 1 && manifest.Version == version, nil
}

// BakedHarnessInstallDir is a baked harness's install directory under a
// baked root.
func BakedHarnessInstallDir(root string, harness HarnessKind) string {
	return ManagedHarnessInstallDir(filepath.Join(root, "harnesses"), harness)
}

// BakedNodeInstallDir is a baked Node.js runtime's directory under a baked
// root.
func BakedNodeInstallDir(root, folder string) string {
	return filepath.Join(root, "node", folder)
}

// ManagedHarnessInstallDir resolves the pinned install directory under a
// managed-harness cache root.
func ManagedHarnessInstallDir(cacheRoot string, harness HarnessKind) string {
	return filepath.Join(cacheRoot, harness.ID(), Pin(harness).InstallID)
}

// ManagedHarnessManifestMatches checks that an installation carries the
// receipt for the current harness pin. Missing and malformed receipts are
// incomplete installs; other read failures are returned with their path for
// diagnostics.
func ManagedHarnessManifestMatches(path string, harness HarnessKind, installID string) (bool, error) {
	manifestPath := filepath.Join(path, ManifestFile)
	body, err := os.ReadFile(manifestPath)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("read managed harness manifest %s: %w", manifestPath, err)
	}
	var manifest ManagedHarnessManifest
	if err := json.Unmarshal(body, &manifest); err != nil {
		return false, nil
	}
	return manifest == ManagedHarnessManifestForInstall(harness, installID), nil
}

const (
	CodexACPPackage    = "@brokkai/codex-acp"
	CodexACPVersion    = "1.16.0"
	CodexCLIVersion    = "0.177.1"
	ClaudeACPVersion   = "0.119.0"
	ClaudeCLIVersion   = "2.1.354"
	KimiVersion        = "2.10.0"
	GrokVersion        = "1.0.112"
	MuseACPPackage     = "@brokkai/muse-acp"
	MuseACPVersion     = "0.29.0"
	MuseVersion        = "1.4.28-R10562.1"
	OpencodeVersion    = "2.5.1"
	DshACPVersion      = "0.8.4"
	DshACPPackage      = "@brokkai/dsh-acp"
	AntigravityVersion = "1.6.1"
	CopilotVersion     = "1.0.128"
	VibeVersion        = "3.2.7"
)

// HarnessNodeMinimumVersion is the oldest Node.js the harness runs on.
func HarnessNodeMinimumVersion(kind HarnessKind) string {
	if kind == HarnessKindDsh {
		return DshACPMinimumNodeVersion
	}
	// @minimax-ai/code 0.8.8 requires 22.19+ and excludes Node 23 and 27+.
	if kind == HarnessKindMcode {
		return "22.19.0"
	}
	return NodeMinimumVersion
}

// NodeVersionIsAtLeast reports whether a Node.js version (`v24.9.0`, with
// optional surrounding space and pre-release suffixes) is at least minimum.
// Missing minor or patch components read as 0; either version failing to
// parse is false.
func NodeVersionIsAtLeast(version, minimum string) bool {
	components := func(version string) ([3]uint64, bool) {
		version = strings.TrimLeft(strings.TrimSpace(version), "v")
		parts := strings.Split(version, ".")
		var result [3]uint64
		for index := range result {
			part := "0"
			if index < len(parts) {
				part = parts[index]
			}
			part, _, _ = strings.Cut(part, "-")
			value, err := strconv.ParseUint(part, 10, 64)
			if err != nil {
				return result, false
			}
			result[index] = value
		}
		return result, true
	}
	have, ok := components(version)
	if !ok {
		return false
	}
	want, ok := components(minimum)
	if !ok {
		return false
	}
	for index := range have {
		if have[index] != want[index] {
			return have[index] > want[index]
		}
	}
	return true
}

// NodeVersionCheckScript is a shell expression that succeeds when `node`
// meets minimum.
func NodeVersionCheckScript(minimum string) string {
	return NodeVersionCheckForScript("node", minimum)
}

// NodeVersionCheckForScript is a shell expression that succeeds when
// executable meets minimum.
func NodeVersionCheckForScript(executable, minimum string) string {
	parts := strings.Split(minimum, ".")
	var major, minor uint64
	var majorErr, minorErr error = errors.New("missing"), errors.New("missing")
	if len(parts) > 0 {
		major, majorErr = strconv.ParseUint(parts[0], 10, 64)
	}
	if len(parts) > 1 {
		minor, minorErr = strconv.ParseUint(parts[1], 10, 64)
	}
	if majorErr != nil || minorErr != nil {
		panic("Node minimum versions start with numeric major and minor versions")
	}
	return fmt.Sprintf(
		"%s -e 'const [major, minor] = process.versions.node.split(\".\").map(Number); process.exit(major > %d || (major === %d && minor >= %d) ? 0 : 1)'",
		executable, major, major, minor,
	)
}

// OpencodeACPScript is the shell commands that start OpenCode's ACP server
// with the executable named by `$opencode`, for the managed install and the
// container fallback alike.
//
// OpenCode 2 keeps its logins in its database, which a session home starts
// without, so the commands first import the logins staging wrote into the
// home (HarnessKind.CredentialFileName). `auth import` adds only the entries
// the database lacks, so a relaunch imports nothing again, and `--standalone`
// keeps it off any OpenCode background service. Its report goes to standard
// error because standard output is the ACP stream, and a failed import fails
// the launch rather than starting a session without the logins.
func OpencodeACPScript() string {
	return opencodeFallbackScript() + ` "$@"`
}

// Keep the persisted fallback byte-for-byte stable for IsFallbackLaunch.
func opencodeFallbackScript() string {
	kind := HarnessKindOpenCode
	return fmt.Sprintf(
		"logins=\"${%s:?}/%s/%s\"; if [ -f \"$logins\" ]; then \"$opencode\" auth import --standalone \"$logins\" >&2 || exit; fi; exec \"$opencode\" %s",
		kind.HomeEnv(), kind.ID(), kind.CredentialFileName(),
		strings.Join(kind.BridgeArgs(ExecutionPolicyConfiguredApprovals), " "),
	)
}

// DshACPInstructionsLimit is the most bytes DSH reads from one instruction
// file (`maxSourceBytes` of its agent-instructions plugin). DSH drops a longer
// file without reporting it.
const DshACPInstructionsLimit = 1024 * 1024

// DshInstructionsBudget is the most instruction text DSH may show the model
// from a session's home and `~/.agents` together. DSH's default is 64 KiB;
// past it DSH drops the session's own file first, or cuts off its end, where
// Mjolnir's notes are. Two files of DshACPInstructionsLimit fit, with room for
// the text DSH writes around them.
const DshInstructionsBudget = 3 * DshACPInstructionsLimit

// UndeliverableDshInstructions is why dsh-acp cannot load an instruction
// file. The controller refuses a session for any of these before it launches
// anything (HarnessProfile.EnsureReadyAt).
//
//sumtype:decl
type UndeliverableDshInstructions interface {
	isUndeliverableDshInstructions()
}

// UndeliverableDshInstructionsNotRegularFile: the path exists but is not a
// regular file.
type UndeliverableDshInstructionsNotRegularFile struct{}

// UndeliverableDshInstructionsTooLong: the file has more bytes than
// DshACPInstructionsLimit.
type UndeliverableDshInstructionsTooLong struct {
	Bytes uint64
}

// UndeliverableDshInstructionsNotUtf8: the file is not UTF-8, and dsh-acp
// refuses instruction files that are not. Line is the line with the first
// byte that is not.
type UndeliverableDshInstructionsNotUtf8 struct {
	Line int
}

func (UndeliverableDshInstructionsNotRegularFile) isUndeliverableDshInstructions() {}
func (UndeliverableDshInstructionsTooLong) isUndeliverableDshInstructions()        {}
func (UndeliverableDshInstructionsNotUtf8) isUndeliverableDshInstructions()        {}

// FindUndeliverableDshInstructions reports whether dsh-acp can load the
// instruction file at path (Rust `undeliverable_dsh_instructions`, renamed
// because the type has the same Go name). A nil result means it can. Like
// dsh-acp, this reads only a regular file.
func FindUndeliverableDshInstructions(path string) (UndeliverableDshInstructions, error) {
	info, err := os.Stat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return UndeliverableDshInstructionsNotRegularFile{}, nil
	}
	tooLong := func(bytes uint64) UndeliverableDshInstructions {
		if bytes > DshACPInstructionsLimit {
			return UndeliverableDshInstructionsTooLong{Bytes: bytes}
		}
		return nil
	}
	if problem := tooLong(uint64(info.Size())); problem != nil {
		return problem, nil
	}
	contents, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	if problem := tooLong(uint64(len(contents))); problem != nil {
		return problem, nil
	}
	if utf8.Valid(contents) {
		return nil, nil
	}
	validUpTo := 0
	for validUpTo < len(contents) {
		r, size := utf8.DecodeRune(contents[validUpTo:])
		if r == utf8.RuneError && size <= 1 {
			break
		}
		validUpTo += size
	}
	return UndeliverableDshInstructionsNotUtf8{Line: bytes.Count(contents[:validUpTo], []byte{'\n'}) + 1}, nil
}

// DshHomeDirectory is the native DSH state directory beneath dsh-acp's data
// directory.
const DshHomeDirectory = "dsh-home"

// DshSdkDirectory holds the SDK profile relative to a DSH home.
const DshSdkDirectory = "profiles/sdk"

// DshSdkMetadataFiles are independent SDK inputs. A compatibility grant
// can exist before DSH creates a package manifest.
func DshSdkMetadataFiles() []string {
	return []string{"package.json", "compatibility.json"}
}

// DshSdkPatchFile is the person's patch of DSH's `sdk` profile, which dsh-acp
// runs, relative to a DSH home. StagedUserPath is where a session's staged
// home holds it, and DshSdkPatchSource which file of a profile home it is.
const DshSdkPatchFile = DshSdkDirectory + "/" + DshHomePatchFile

// dshSdkPatchSources are the places a profile home may hold that patch. A
// profile home is DSH's own home, so the first is where DSH keeps it. Releases
// through 3.15.0 read only the second, so profiles made for them keep it there
// (#2269).
var dshSdkPatchSources = [2]string{DshSdkPatchFile, DshHomeDirectory + "/" + DshSdkPatchFile}

// DshSdkPatchSource is the SDK patch of the profile in home. DSH's own place
// counts first, also when the file there is invalid or cannot be read, so that
// this is reported rather than passed over. The other place counts only when
// DSH's own holds no file or an empty list: DSH generates a file with an empty
// list when it first runs the `sdk` profile.
func DshSdkPatchSource(home string) string {
	return filepath.Join(home, dshSdkPatchPlace(home))
}

// DshProfilePatchFiles lists the selected SDK and home patches in DSH
// application order, slash-relative to home, even when absent.
func DshProfilePatchFiles(home string) []string {
	return []string{dshSdkPatchPlace(home), DshHomePatchFile}
}

func dshSdkPatchPlace(home string) string {
	own, earlier := dshSdkPatchSources[0], dshSdkPatchSources[1]
	root, err := os.OpenRoot(home)
	if err != nil {
		return own // Validation reports unreadable homes.
	}
	defer root.Close() //nolint:errcheck // read-only handle
	if _, err := root.Stat(earlier); errors.Is(err, fs.ErrNotExist) {
		return own
	}
	kind, text, err := ReadDshPatch(root, own)
	if err != nil || kind == RegularFileNotRegular {
		return own
	}
	if kind == RegularFileBytes {
		if entries, err := DshPatchEntries(text); err != nil || len(entries) > 0 {
			return own
		}
	}
	return earlier
}

// ReadDshPatch follows relative links within the profile and checks the opened
// file before reading so a concurrent replacement cannot substitute a FIFO.
func ReadDshPatch(root *os.Root, name string) (RegularFileKind, []byte, error) {
	return readRegularFile(name, root.OpenFile, root.Stat, nil)
}

var errDshPatchNotAList = errors.New("not one YAML list of mappings")

// DshPatchEntries are the entries of a DSH patch file. A file that is YAML but
// not one list of mappings, which DSH refuses, is errDshPatchNotAList.
func DshPatchEntries(text []byte) ([]*yaml.Node, error) {
	var documents []*yaml.Node
	decoder := yaml.NewDecoder(bytes.NewReader(text))
	for {
		var document yaml.Node
		err := decoder.Decode(&document)
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, err
		}
		documents = append(documents, document.Content...)
	}
	if len(documents) != 1 || documents[0].Kind != yaml.SequenceNode {
		return nil, errDshPatchNotAList
	}
	entries := documents[0].Content
	for _, entry := range entries {
		if entry.Kind == yaml.AliasNode {
			entry = entry.Alias
		}
		if entry.Kind != yaml.MappingNode {
			return nil, errDshPatchNotAList
		}
	}
	return entries, nil
}

// McodeConfigFile is mcode's configuration in its data directory.
const McodeConfigFile = "config.yaml"

// McodeProviderConfig is the provider part of that file for every mcode home
// Mjolnir writes: the key comes from the environment.
const McodeProviderConfig = "minimax_api:\n  apiKey: '${MINIMAX_API_KEY}'\nminimaxModelSource: minimax_api_key\ndefaultModel: minimax_api/MiniMax-M4\n"

// WriteMcodeHome writes the files every mcode home needs into home: its
// configuration, and the region that picks mcode's default endpoint.
func WriteMcodeHome(home, config string) error {
	if err := os.WriteFile(filepath.Join(home, McodeConfigFile), []byte(config), 0o666); err != nil {
		return err
	}
	preferences := filepath.Join(home, "preferences")
	if err := os.MkdirAll(preferences, 0o777); err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(preferences, "mcode-region.json"),
		[]byte(`{"version":1,"regions":{"prod":"en"},"updatedAtMs":0}`), 0o666)
}

// DshHomePatchFile is the home-level patch layer DSH applies over every
// profile's composition.
const DshHomePatchFile = "cordis.patch.yml"

// DshNativeSubagentPluginRows are the DSH base-bundle rows that provide
// native sub-agents, their tools, the identity prompt and the delegation
// features built on them. DSH loads them for every profile, so a session
// that must not delegate natively removes them with DshNativeSubagentsPatch.
// The ids are the pinned DSH base bundle's;
// `tests/e2e/dsh_native_subagent_patch.py` checks them against the pinned
// dsh-acp installation.
var DshNativeSubagentPluginRows = []string{
	"subagent",
	"agent-team",
	"tool-agent-team",
	"subagent-spawn-in-process",
	"subagent-fork-in-process",
	"tool-subagent-control",
	"tool-subagent",
	"tool-subagent-fork",
	"workflow-ptc",
	"tool-workflow",
}

// DshSessionHomePatch is the DSH home patch for one launch: the
// `agent-instructions` row, and DshNativeSubagentsPatch when
// suppressNativeSubagents. suppressNativeSubagents comes from the session's
// effective delegation policy (SubagentPolicy.SuppressesNative), so this file
// applies exactly the decision the harness-neutral launchers make.
//
// The row is on and has DshInstructionsBudget, because it is what shows the
// model the staged AGENTS.md. DSH replaces a row's whole config with that of a
// later patch, so the row also repeats what sdkPatch, the session's staged
// DshSdkPatchFile, sets there. It contains the SDK rows followed by the
// person's home patch rows. The error names what the launch patch omits.
func DshSessionHomePatch(sdkPatch []byte, suppressNativeSubagents bool) (string, error) {
	patch := fmt.Sprintf("- id: agent-instructions\n  disabled: false\n  config:\n    maxBytes: %d\n", DshInstructionsBudget)
	settings, err := dshInstructionSettings(sdkPatch)
	patch += settings
	if suppressNativeSubagents {
		patch += DshNativeSubagentsPatch()
	}
	return patch, err
}

// dshInstructionSettings is the part of the `agent-instructions` config in
// sdkPatch that a session keeps, as lines of a YAML mapping.
//
// DSH does not load the plugin at all when one setting is invalid, and the
// model then gets no instructions. So only the known lists of names are kept,
// and only when each name is plain text. The size limits are Mjolnir's: with a
// lower one DSH would leave out or cut off the staged AGENTS.md.
func dshInstructionSettings(sdkPatch []byte) (string, error) {
	var entries []yaml.Node
	if err := yaml.Unmarshal(sdkPatch, &entries); err != nil {
		return "", err
	}
	written := func(node *yaml.Node) *yaml.Node {
		if node.Kind == yaml.AliasNode {
			return node.Alias
		}
		return node
	}
	var config, disabled *yaml.Node
	for index := range entries {
		var entry struct {
			ID       string    `yaml:"id"`
			Name     string    `yaml:"name"`
			Insert   yaml.Node `yaml:"insert"`
			Config   yaml.Node `yaml:"config"`
			Disabled yaml.Node `yaml:"disabled"`
		}
		// DSH skips an entry that names another plugin than the row's.
		if entries[index].Decode(&entry) != nil || entry.ID != "agent-instructions" || !entry.Insert.IsZero() ||
			entry.Name != "" && entry.Name != "@deepseek-ai/dsh-agent-instructions" {
			continue
		}
		if !entry.Config.IsZero() {
			config = written(&entry.Config)
		}
		if !entry.Disabled.IsZero() {
			disabled = written(&entry.Disabled)
		}
	}
	var omitted []error
	if disabled != nil && disabled.Value != "false" && disabled.ShortTag() != "!!null" {
		omitted = append(omitted, errors.New("agent-instructions stays on: it delivers the session's instructions"))
	}
	if config == nil {
		return "", errors.Join(omitted...)
	}
	if config.Kind != yaml.MappingNode {
		return "", errors.Join(append(omitted, errors.New("the config of agent-instructions is not a mapping"))...)
	}
	var settings strings.Builder
	for index := 0; index+1 < len(config.Content); index += 2 {
		key, value := written(config.Content[index]).Value, written(config.Content[index+1])
		switch key {
		case "maxBytes", "maxSourceBytes":
			continue
		case "projectRootMarkers", "instructionFileCandidates", "localInstructionFileCandidates":
		default:
			omitted = append(omitted, fmt.Errorf("agent-instructions setting %q is not one Mjolnir knows", key))
			continue
		}
		names := make([]string, 0, len(value.Content))
		plain := value.Kind == yaml.SequenceNode
		for _, item := range value.Content {
			item = written(item)
			// A `!!js` value, which DSH computes, has a tag of its own.
			plain = plain && item.Kind == yaml.ScalarNode && item.ShortTag() == "!!str"
			names = append(names, item.Value)
		}
		if !plain {
			omitted = append(omitted, fmt.Errorf("agent-instructions setting %s is not a list of plain names", key))
			continue
		}
		// JSON is YAML too, and quotes every name.
		list, err := json.Marshal(names)
		if err != nil {
			return "", err
		}
		fmt.Fprintf(&settings, "    %s: %s\n", key, list)
	}
	return settings.String(), errors.Join(omitted...)
}

// DshNativeSubagentsPatch is the part of a DSH home patch that removes native
// sub-agents.
func DshNativeSubagentsPatch() string {
	var patch strings.Builder
	patch.WriteString("# Mjolnir suppresses DSH's own delegation plugins for this session.\n" +
		"# The ids are the pinned DSH base bundle's native-delegation rows.\n")
	for _, id := range DshNativeSubagentPluginRows {
		fmt.Fprintf(&patch, "- id: %s\n  disabled: true\n", id)
	}
	return patch.String()
}

// DshLaunchEnvironment is the environment dsh-acp launches with: DSH's
// private home inside the staged data directory, and an empty
// `DSH_ACP_SYSTEM_PROMPT`.
func DshLaunchEnvironment(environment map[string]string) (map[string]string, error) {
	data, ok := environment[HarnessKindDsh.HomeEnv()]
	if !ok || data == "" {
		return nil, errors.New("Mjolnir requires DSH_ACP_DATA_DIR to keep dsh-acp sessions outside the workspace")
	}
	return map[string]string{
		"DSH_ACP_DSH_HOME":      Text(Join(data, DshHomeDirectory)),
		"DSH_ACP_SYSTEM_PROMPT": "",
	}, nil
}

func legacyDshHomeScript() string {
	data := HarnessKindDsh.HomeEnv()
	return fmt.Sprintf(
		"if [ -z \"${%s:-}\" ]; then echo 'Mjolnir requires %s to keep dsh-acp sessions outside the workspace' >&2; exit 1; fi; DSH_ACP_DSH_HOME=\"${%s}/%s\"; export DSH_ACP_DSH_HOME; DSH_ACP_SYSTEM_PROMPT=; export DSH_ACP_SYSTEM_PROMPT; exec \"$@\"",
		data, data, data, DshHomeDirectory,
	)
}

// parseDshACPVersion splits `major.minor.patch` into numbers. Any further
// components are ignored; a missing or non-numeric component (a prerelease
// such as `0.9.0-rc.1` included) makes the version unparsable.
func parseDshACPVersion(version string) ([3]uint64, bool) {
	parts := strings.Split(version, ".")
	if len(parts) < 3 {
		return [3]uint64{}, false
	}
	var parsed [3]uint64
	for index := range parsed {
		value, ok := parseRustUnsigned(parts[index])
		if !ok {
			return [3]uint64{}, false
		}
		parsed[index] = value
	}
	return parsed, true
}

// dshACPRequiredVersion is the pinned release, the oldest a target's own
// `dsh-acp` may be: earlier patch releases of the same minor carry defects
// the pin fixes (0.8.0 fails every turn longer than 180 s).
func dshACPRequiredVersion() [3]uint64 {
	version, ok := parseDshACPVersion(DshACPVersion)
	if !ok {
		panic("DSH_ACP_VERSION is numeric major.minor.patch")
	}
	return version
}

// dshACPVersionLess orders versions as Rust's tuple comparison does.
func dshACPVersionLess(left, right [3]uint64) bool {
	for index := range left {
		if left[index] != right[index] {
			return left[index] < right[index]
		}
	}
	return false
}

// DshACPVersionSupported reports whether `dsh-acp --version` output names a
// release at least as new as DshACPVersion. Unparsable output is
// unsupported.
func DshACPVersionSupported(versionOutput string) bool {
	version, ok := strings.CutPrefix(versionOutput, "dsh-acp ")
	if !ok {
		return false
	}
	parsed, ok := parseDshACPVersion(strings.TrimSpace(version))
	if !ok {
		return false
	}
	required := dshACPRequiredVersion()
	for index := range parsed {
		if parsed[index] != required[index] {
			return parsed[index] > required[index]
		}
	}
	return true
}

func dshACPVersionSupportedScriptFor(required [3]uint64) string {
	major, minor, patch := required[0], required[1], required[2]
	return fmt.Sprintf(
		"{ reported=\"$(dsh-acp --version 2>/dev/null)\" || reported=; case \"$reported\" in 'dsh-acp '*.*.*) reported=\"${reported#dsh-acp }\" ;; *) reported= ;; esac; found_major=\"${reported%%%%.*}\"; rest=\"${reported#*.}\"; found_minor=\"${rest%%%%.*}\"; rest=\"${rest#*.}\"; found_patch=\"${rest%%%%.*}\"; case \"$found_major\" in ''|*[!0-9]*) found_major= ;; esac; case \"$found_minor\" in ''|*[!0-9]*) found_minor= ;; esac; case \"$found_patch\" in ''|*[!0-9]*) found_patch= ;; esac; [ -n \"$found_major\" ] && [ -n \"$found_minor\" ] && [ -n \"$found_patch\" ] && { [ \"$found_major\" -gt %[1]d ] || { [ \"$found_major\" -eq %[1]d ] && { [ \"$found_minor\" -gt %[2]d ] || { [ \"$found_minor\" -eq %[2]d ] && [ \"$found_patch\" -ge %[3]d ]; }; }; }; }; }",
		major, minor, patch,
	)
}

// dshACPLaunchScriptForVersion is the launch script a release pinned to
// version generated; false unless version is exactly canonical
// major.minor.patch.
func dshACPLaunchScriptForVersion(version string, includeBaked bool) (string, bool) {
	required, ok := parseDshACPVersion(version)
	if !ok || version != fmt.Sprintf("%d.%d.%d", required[0], required[1], required[2]) {
		return "", false
	}
	nodeCheck := NodeVersionCheckScript(DshACPMinimumNodeVersion)
	bakedCheck := ""
	if includeBaked {
		baked := Text(filepath.Join(BakedHarnessRoot, managedHarnessesDir, HarnessKindDsh.ID(), "dsh-acp-"+version, "dsh-acp"))
		bakedCheck = "elif [ -x '" + baked + "' ] && command -v node >/dev/null 2>&1 && " + nodeCheck + "; then set -- '" + baked + "'; "
	}
	return "if command -v dsh-acp >/dev/null 2>&1 && command -v node >/dev/null 2>&1 && " + nodeCheck + " && " + dshACPVersionSupportedScriptFor(required) + "; then " +
		"set -- dsh-acp; " +
		bakedCheck +
		"elif command -v node >/dev/null 2>&1 && " + nodeCheck + " && command -v npm >/dev/null 2>&1 && command -v npx >/dev/null 2>&1; then " +
		"set -- npx -y " + DshACPPackage + "@" + version + "; " +
		"else echo 'Mjolnir requires dsh-acp " + version + " or newer with Node.js " + DshACPMinimumNodeVersion + "+; install or upgrade dsh-acp, Node.js, npm, and npx in the target environment' >&2; exit 127; fi; " +
		legacyDshHomeScript(), true
}

// FallbackLaunch is the shell launcher used by container targets when
// Mjolnir's worker has not replaced it with a managed installation. Workers
// also use this value to distinguish the built-in fallback from a custom
// launch command.
func FallbackLaunch(harness HarnessKind, policy ExecutionPolicy) (string, []string) {
	switch harness {
	case HarnessKindRiver:
		return harness.CLIBinaryName(), harness.BridgeArgs(policy)
	case HarnessKindMcode:
		return "mcode", []string{"acp"}
	case HarnessKindVibe:
		return "sh", []string{"-c", "if command -v vibe-acp >/dev/null 2>&1; then exec vibe-acp; elif [ -x \"$HOME/.local/bin/vibe-acp\" ]; then exec \"$HOME/.local/bin/vibe-acp\"; else echo 'Mjolnir needs vibe-acp on PATH or a Mjolnir-managed installation' >&2; exit 127; fi"}
	case HarnessKindCopilot:
		return "sh", []string{"-c", "if command -v copilot >/dev/null 2>&1; then exec copilot --acp; elif [ -x \"$HOME/.local/bin/copilot\" ]; then exec \"$HOME/.local/bin/copilot\" --acp; else echo 'Mjolnir needs Copilot CLI on PATH or a Mjolnir-managed installation' >&2; exit 127; fi"}
	case HarnessKindAntigravity:
		flag, _ := harness.LaunchFlagFor(policy)
		return "sh", []string{"-c", fmt.Sprintf("if command -v agy >/dev/null 2>&1; then agy=agy; elif [ -x \"$HOME/.local/bin/agy\" ]; then agy=\"$HOME/.local/bin/agy\"; else echo 'Antigravity requires agy installed on this target (PATH or ~/.local/bin/agy)' >&2; exit 127; fi; exec \"$agy\" acp --gemini-dir \"$MJ_ANTIGRAVITY_HOME\" --disable-telemetry %s", flag)}
	case HarnessKindMuseNative:
		acp := strings.Join(harness.BridgeArgs(policy), " ")
		return "sh", []string{"-c", fmt.Sprintf("if command -v muse >/dev/null 2>&1; then exec muse %s; elif [ -x \"$HOME/.local/bin/muse\" ]; then exec \"$HOME/.local/bin/muse\" %s; else echo 'Mjolnir needs Muse Code on PATH or a Mjolnir-managed installation' >&2; exit 127; fi", acp, acp)}
	case HarnessKindCodex, HarnessKindClaude, HarnessKindMuse:
		bridge, ok := NpmBridgeFor(harness)
		if !ok {
			panic("npm harness has a bridge")
		}
		return "sh", []string{"-c", bridge.BootstrapScript()}
	case HarnessKindDsh:
		script, ok := dshACPLaunchScriptForVersion(DshACPVersion, true)
		if !ok {
			panic("DSH_ACP_VERSION is numeric major.minor.patch")
		}
		return "sh", []string{"-c", script}
	case HarnessKindKimi:
		return "sh", []string{"-c", "if command -v kimi >/dev/null 2>&1; then exec kimi acp; elif [ -x \"$HOME/.kimi-code/bin/kimi\" ]; then exec \"$HOME/.kimi-code/bin/kimi\" acp; else echo 'Mjolnir needs compatible Kimi Code on PATH or a Mjolnir-managed installation' >&2; exit 127; fi"}
	case HarnessKindGrok:
		acp := strings.Join(harness.BridgeArgs(policy), " ")
		return "sh", []string{"-c", fmt.Sprintf("if command -v grok >/dev/null 2>&1; then exec grok %s; elif [ -x \"$GROK_HOME/bin/grok\" ]; then exec \"$GROK_HOME/bin/grok\" %s; elif [ -x \"$HOME/.grok/bin/grok\" ]; then exec \"$HOME/.grok/bin/grok\" %s; else echo 'Mjolnir needs compatible Grok Build on PATH or a Mjolnir-managed installation' >&2; exit 127; fi", acp, acp, acp)}
	case HarnessKindOpenCode:
		return "sh", []string{"-c", "if command -v opencode >/dev/null 2>&1; then opencode=opencode; elif [ -x \"$HOME/.opencode/bin/opencode\" ]; then opencode=\"$HOME/.opencode/bin/opencode\"; else echo 'Mjolnir needs compatible OpenCode on PATH or a Mjolnir-managed installation' >&2; exit 127; fi; " + opencodeFallbackScript()}
	}
	panic(fmt.Sprintf("unknown harness kind %v", harness))
}

// TargetLaunchRefusal is why a harness cannot launch on a host running os.
// Registration, automatic placement (the daemon's candidate filter) and
// preflight use this one decision.
func TargetLaunchRefusal(harness HarnessKind, os SshHostOs) (l10n.Message, bool) {
	if !os.IsWindows() {
		return l10n.Message{}, false
	}
	switch harness {
	case HarnessKindRiver:
		return l10n.Msg(RiverTargetError), true
	case HarnessKindAntigravity:
		return l10n.Msg("Antigravity sessions are not yet supported on Windows targets: its launcher needs an absolute home directory"), true
	case HarnessKindDsh:
		return l10n.Msg("DSH sessions are not yet supported on Windows targets: its launcher prepares its home and checks its version"), true
	default:
		return l10n.Message{}, false
	}
}

// IsFallbackLaunch reports whether a persisted launch description is the one
// Mjolnir generated for this harness, rather than a command supplied by a
// caller.
func IsFallbackLaunch(harness HarnessKind, policy ExecutionPolicy, command string, args []string) bool {
	expectedCommand, expectedArgs := FallbackLaunch(harness, policy)
	if command == expectedCommand && slices.Equal(args, expectedArgs) {
		return true
	}
	return harness == HarnessKindDsh && isDshFallbackLaunch(command, args)
}

// isDshFallbackLaunch recognizes generated DSH launch scripts from current
// and prior pin releases so upgraded workers replace saved launch
// descriptions with the new pin while leaving custom shell wrappers
// untouched.
func isDshFallbackLaunch(command string, args []string) bool {
	if command != "sh" || len(args) != 2 || args[0] != "-c" {
		return false
	}
	_, rest, ok := strings.Cut(args[1], "set -- npx -y "+DshACPPackage+"@")
	if !ok {
		return false
	}
	version, _, ok := strings.Cut(rest, ";")
	if !ok {
		return false
	}
	const v276 = "if command -v dsh-acp >/dev/null 2>&1 && command -v node >/dev/null 2>&1 && node -e 'const [major, minor] = process.versions.node.split(\".\").map(Number); process.exit(major > 24 || (major === 24 && minor >= 9) ? 0 : 1)' && { reported=\"$(dsh-acp --version 2>/dev/null)\" || reported=; case \"$reported\" in 'dsh-acp '*) reported=\"${reported#dsh-acp }\" ;; *) reported= ;; esac; major=\"${reported%%.*}\"; rest=\"${reported#*.}\"; minor=\"${rest%%.*}\"; case \"$major\" in ''|*[!0-9]*) major= ;; esac; case \"$minor\" in ''|*[!0-9]*) minor= ;; esac; [ -n \"$major\" ] && [ -n \"$minor\" ] && { [ \"$major\" -gt 0 ] || { [ \"$major\" -eq 0 ] && [ \"$minor\" -ge 8 ]; }; }; }; then set -- dsh-acp; elif [ -x '/opt/mj-harnesses/harnesses/dsh/dsh-acp-0.8.0/dsh-acp' ] && command -v node >/dev/null 2>&1 && node -e 'const [major, minor] = process.versions.node.split(\".\").map(Number); process.exit(major > 24 || (major === 24 && minor >= 9) ? 0 : 1)'; then set -- '/opt/mj-harnesses/harnesses/dsh/dsh-acp-0.8.0/dsh-acp'; elif command -v node >/dev/null 2>&1 && node -e 'const [major, minor] = process.versions.node.split(\".\").map(Number); process.exit(major > 24 || (major === 24 && minor >= 9) ? 0 : 1)' && command -v npm >/dev/null 2>&1 && command -v npx >/dev/null 2>&1; then set -- npx -y @brokkai/dsh-acp@0.8.0; else echo 'Mjolnir requires dsh-acp 0.8.0 or newer with Node.js 24.9.0+; install or upgrade dsh-acp, Node.js, npm, and npx in the target environment' >&2; exit 127; fi; if [ -z \"${DSH_ACP_DATA_DIR:-}\" ]; then echo 'Mjolnir requires DSH_ACP_DATA_DIR to keep dsh-acp sessions outside the workspace' >&2; exit 1; fi; DSH_ACP_DSH_HOME=\"${DSH_ACP_DATA_DIR}/dsh-home\"; export DSH_ACP_DSH_HOME; DSH_ACP_SYSTEM_PROMPT=; export DSH_ACP_SYSTEM_PROMPT; exec \"$@\""
	if parsed, ok := parseDshACPVersion(version); ok && parsed[0] == 0 && parsed[1] >= 4 && parsed[1] <= 8 &&
		(parsed[1] < 8 || parsed[2] == 0) {
		minor := parsed[1]
		baked := strings.ReplaceAll(strings.ReplaceAll(v276, "0.8.0", version),
			"[ \"$minor\" -ge 8 ]", fmt.Sprintf("[ \"$minor\" -ge %d ]", minor))
		if args[1] == baked {
			return true
		}
		// Earlier pre-image releases used a nested PATH check and did not
		// yet require a Node version probe or an isolated DSH home.
		if minor <= 7 {
			gateStart := strings.Index(baked, "{ reported=\"")
			gateEnd := strings.Index(baked, "; then set -- dsh-acp;")
			if gateStart < 0 {
				panic("legacy version gate")
			}
			if gateEnd < 0 {
				panic("legacy gate end")
			}
			gate := baked[gateStart:gateEnd]
			home := legacyDshHomeScript()
			oldHome := strings.ReplaceAll(home, "DSH_ACP_DSH_HOME=\"${DSH_ACP_DATA_DIR}/dsh-home\"; export DSH_ACP_DSH_HOME; ", "")
			for _, suffix := range []string{home, oldHome} {
				expected := "if command -v dsh-acp >/dev/null 2>&1; then if " + gate + "; then set -- dsh-acp; elif command -v node >/dev/null 2>&1 && command -v npm >/dev/null 2>&1 && command -v npx >/dev/null 2>&1; then set -- npx -y " + DshACPPackage + "@" + version + "; else echo 'Mjolnir requires dsh-acp " + version + " or newer to load AGENTS.md; upgrade it or install Node.js 22+, npm, and npx to use the pinned release' >&2; exit 127; fi; elif command -v node >/dev/null 2>&1 && command -v npm >/dev/null 2>&1 && command -v npx >/dev/null 2>&1; then set -- npx -y " + DshACPPackage + "@" + version + "; else echo 'Mjolnir needs dsh-acp or Node.js, npm, and npx on PATH; install one in the target environment' >&2; exit 127; fi; " + suffix
				if args[1] == expected {
					return true
				}
			}
		}
		start := strings.Index(baked, "elif [ -x '/opt/mj-harnesses/")
		end := strings.Index(baked, "elif command -v node")
		if start >= 0 && end >= 0 {
			preBaked := baked[:start] + baked[end:]
			if args[1] == preBaked {
				return true
			}
		}
	}
	if parsed, ok := parseDshACPVersion(version); !ok || dshACPVersionLess(parsed, [3]uint64{0, 8, 1}) {
		return false
	}
	for _, includeBaked := range []bool{true, false} {
		if expected, ok := dshACPLaunchScriptForVersion(version, includeBaked); ok && args[1] == expected {
			return true
		}
	}
	return false
}

// NpmBridge is the built-in npm launcher, selected on the worker before ACP
// startup.
type NpmBridge struct {
	Command string
	Package string
	Version string
}

// NpmBridgeFor is Rust `npm_bridge` (renamed because the type has the same Go
// name).
func NpmBridgeFor(kind HarnessKind) (NpmBridge, bool) {
	switch kind {
	case HarnessKindCodex:
		return NpmBridge{Command: "codex-acp", Package: CodexACPPackage, Version: CodexACPVersion}, true
	case HarnessKindClaude:
		return NpmBridge{Command: "claude-agent-acp", Package: "@agentclientprotocol/claude-agent-acp", Version: ClaudeACPVersion}, true
	case HarnessKindDsh:
		return NpmBridge{Command: "dsh-acp", Package: DshACPPackage, Version: DshACPVersion}, true
	case HarnessKindMuse:
		// The npm package carries the adapter only; the native Muse server
		// keeps its own verified download.
		return NpmBridge{Command: "muse-acp", Package: MuseACPPackage, Version: MuseACPVersion}, true
	default:
		return NpmBridge{}, false
	}
}

// HarnessUsesNodeRuntime reports whether preparing this harness may need
// Node.js, npm, and npx.
//
// Kimi, Grok, and OpenCode install and launch native executables. Codex,
// Claude, Muse, and DSH install npm packages or adapters.
func HarnessUsesNodeRuntime(kind HarnessKind) bool {
	switch kind {
	case HarnessKindCodex, HarnessKindClaude, HarnessKindMuse, HarnessKindDsh, HarnessKindMcode:
		return true
	default:
		return false
	}
}

func (b NpmBridge) MatchesLauncher(command string, args []string) bool {
	return (command == b.Command && len(args) == 0) || b.IsLegacyLauncher(command, args)
}

// BootstrapScript keeps launch descriptions usable by older workers,
// including reviewers on a busy worker that cannot upgrade yet. New workers
// resolve this before ACP.
func (b NpmBridge) BootstrapScript() string {
	return b.scriptForVersion(b.Version, "")
}

// IsLegacyLauncher recognizes persisted launch descriptions from before
// worker-side selection. Match the entire generated script; arbitrary shell
// wrappers stay custom.
func (b NpmBridge) IsLegacyLauncher(command string, args []string) bool {
	if command != "sh" || len(args) != 2 || args[0] != "-c" {
		return false
	}
	marker := "exec npx -y " + b.Package + "@"
	index := strings.LastIndex(args[1], marker)
	if index < 0 {
		return false
	}
	version := args[1][index+len(marker):]
	if version == "" {
		return false
	}
	for _, c := range []byte(version) {
		if !(harnessRuntimeIsASCIIAlphanumeric(c) || strings.IndexByte(".-+", c) >= 0) {
			return false
		}
	}
	return args[1] == b.scriptForVersion(version, "")
}

func harnessRuntimeIsASCIIAlphanumeric(c byte) bool {
	return ('0' <= c && c <= '9') || ('a' <= c && c <= 'z') || ('A' <= c && c <= 'Z')
}

// BootstrapScriptWithArgs forwards positional arguments to either adapter.
func (b NpmBridge) BootstrapScriptWithArgs() string {
	return b.scriptForVersion(b.Version, ` "$@"`)
}

func (b NpmBridge) scriptForVersion(version, suffix string) string {
	check := ""
	if b.Package == CodexACPPackage {
		check = fmt.Sprintf(" && [ \"$(codex-acp --version 2>/dev/null)\" = \"%s %s\" ]", b.Package, version)
	}
	nodeCheck := "if ! command -v node >/dev/null 2>&1 || ! command -v npm >/dev/null 2>&1 || ! command -v npx >/dev/null 2>&1; then echo 'Mjolnir needs Node.js, npm, and npx on PATH; install Node in the target environment' >&2; exit 127; fi"
	return fmt.Sprintf("if command -v %s >/dev/null 2>&1%s; then exec %s%s; fi; %s; exec npx -y %s@%s%s",
		b.Command, check, b.Command, suffix, nodeCheck, b.Package, version, suffix)
}

type HarnessPin struct {
	// InstallID is the identity of the installed content, and the directory
	// name under the harness cache. Change it whenever the installed bytes
	// change, including a change to the harness asset `package.json`, or
	// when receipts from earlier packaging no longer establish that an
	// installation is usable.
	InstallID      string
	DisplayVersion string
	Entrypoint     string
	CLIEntrypoint  string
	// LazyHelpers are the executables this harness spawns
	// lazily for itself (on first use, after its session is configured),
	// from inside this install. The work-facts scan trusts only these
	// names as provenance that a late process is the harness's own; an
	// agent shell can exec any other installed binary (a nested
	// `codex exec`) and that stays the agent's work.
	LazyHelpers []LazyHelper
}

// LazyHelper is a long-lived executable a harness starts for itself after
// its session is configured.
type LazyHelper struct {
	// Exe is the executable's base name, without a Windows ".exe".
	Exe string
	// Parent, when set, is the base name of the only executable that
	// starts it. A helper that is also the name of the harness's own
	// binary needs it: an agent can run that binary too, and the process is
	// told apart only by who started it.
	Parent string
}

// LazyHelpers are the declared lazy helpers for this harness (see
// HarnessPin.LazyHelpers); nil for harnesses with none known.
func (kind HarnessKind) LazyHelpers() []LazyHelper {
	return Pin(kind).LazyHelpers
}

func Pin(kind HarnessKind) HarnessPin {
	switch kind {
	case HarnessKindRiver:
		return HarnessPin{DisplayVersion: "river-acp (local)", Entrypoint: kind.CLIBinaryName(), CLIEntrypoint: kind.CLIBinaryName()}
	case HarnessKindMcode:
		return HarnessPin{InstallID: "mcode-0.8.8", DisplayVersion: "MiniMax Code 0.8.8", Entrypoint: "node_modules/.bin/mcode", CLIEntrypoint: "node_modules/.bin/mcode"}
	case HarnessKindAntigravity:
		return HarnessPin{InstallID: "antigravity-1.6.1", DisplayVersion: AntigravityVersion, Entrypoint: "bin/agy", CLIEntrypoint: "bin/agy"}
	case HarnessKindMuse:
		// LazyHelpers: muse-acp starts its read-only reviewer host, another
		// `muse serve` with --no-session-log, at a session's first turn and
		// restarts it, and restarts the main host the same way; both are
		// children of the muse-acp binary. The same binary is the sandbox
		// wrapper of a tool command and the agent can run it, so only a
		// `muse` that muse-acp itself started counts.
		return HarnessPin{InstallID: "muse-acp-0.29.0_muse-1.4.28-R10562.1", DisplayVersion: "muse-acp 0.29.0 + Muse Code 1.4.28-R10562.1", Entrypoint: "bin/muse", CLIEntrypoint: "bin/muse", LazyHelpers: []LazyHelper{{Exe: "muse", Parent: "muse-acp"}}}
	case HarnessKindMuseNative:
		return HarnessPin{InstallID: "muse-native-1.4.28-R10562.1", DisplayVersion: "Muse Code 1.4.28-R10562.1 (native ACP)", Entrypoint: "bin/muse", CLIEntrypoint: "bin/muse"}
	case HarnessKindCodex:
		// pkg2: require a runnable CLI even when npm reports success.
		// LazyHelpers: codex spawns its code-mode host beside the CLI on
		// the first exec tool call, long after configuration.
		return HarnessPin{InstallID: "brokkai-codex-acp-1.16.0_codex-0.177.1_pkg2", DisplayVersion: "@brokkai/codex-acp 1.16.0 + codex 0.177.1", Entrypoint: "node_modules/.bin/codex-acp", CLIEntrypoint: CodexCLIEntrypoint, LazyHelpers: []LazyHelper{{Exe: "codex-code-mode-host"}}}
	case HarnessKindClaude:
		// pkg2 approved the native install script. pkg3 requires the
		// installed CLI to run before issuing a receipt.
		return HarnessPin{InstallID: "claude-agent-acp-0.119.0_claude-2.1.354_pkg3", DisplayVersion: "claude-agent-acp 0.119.0 + Claude Code 2.1.354", Entrypoint: "node_modules/.bin/claude-agent-acp", CLIEntrypoint: "node_modules/.bin/claude"}
	case HarnessKindKimi:
		return HarnessPin{InstallID: "kimi-2.10.0", DisplayVersion: "Kimi Code 2.10.0", Entrypoint: "bin/kimi", CLIEntrypoint: "bin/kimi"}
	case HarnessKindGrok:
		return HarnessPin{InstallID: "grok-1.0.112", DisplayVersion: "Grok 1.0.112", Entrypoint: "bin/grok", CLIEntrypoint: "bin/grok"}
	case HarnessKindOpenCode:
		return HarnessPin{InstallID: "opencode-2.5.1", DisplayVersion: "OpenCode 2.5.1", Entrypoint: "opencode", CLIEntrypoint: "opencode"}
	case HarnessKindVibe:
		return HarnessPin{InstallID: "vibe-" + VibeVersion, DisplayVersion: "Mistral Vibe " + VibeVersion, Entrypoint: "vibe-acp", CLIEntrypoint: "vibe-acp"}
	case HarnessKindCopilot:
		return HarnessPin{InstallID: "copilot-1.0.128", DisplayVersion: "Copilot CLI 1.0.128", Entrypoint: "bin/copilot", CLIEntrypoint: "bin/copilot"}
	case HarnessKindDsh:
		return HarnessPin{InstallID: "dsh-acp-0.8.4_pkg2", DisplayVersion: "dsh-acp 0.8.4", Entrypoint: "node_modules/.bin/dsh-acp", CLIEntrypoint: "node_modules/.bin/dsh-acp"}
	}
	panic(fmt.Sprintf("unknown harness kind %v", kind))
}

// RuntimeProvenance is a legacy receipt shape retained to decode journals and
// events from shipped releases.
type RuntimeProvenance string

const (
	RuntimeProvenanceManagedInstallation RuntimeProvenance = "managed_installation"
	RuntimeProvenanceTargetInstallation  RuntimeProvenance = "target_installation"
)

type RuntimeComponent struct {
	Name    string  `json:"name"`
	Version *string `json:"version"`
	Sha256  *string `json:"sha256"`
}

// RuntimeIdentity is the historical runtime identity; new workers no longer
// inspect installations.
type RuntimeIdentity struct {
	ID                *string            `json:"id"`
	Harness           HarnessKind        `json:"harness"`
	Platform          string             `json:"platform"`
	Provenance        RuntimeProvenance  `json:"provenance"`
	Components        []RuntimeComponent `json:"components"`
	UnavailableReason *string            `json:"unavailable_reason"`
}

// RuntimeReceipt is one immutable initialization, identified by its position
// in the worker journal. Identity is flattened into the receipt's object.
type RuntimeReceipt struct {
	Identity     RuntimeIdentity
	EventOrdinal uint64
	ObservedAtMs int64
}

func (r RuntimeReceipt) MarshalJSON() ([]byte, error) {
	identity := r.Identity
	if identity.Components == nil {
		identity.Components = []RuntimeComponent{}
	}
	body, err := json.Marshal(identity)
	if err != nil {
		return nil, err
	}
	tail, err := json.Marshal(struct {
		EventOrdinal uint64 `json:"event_ordinal"`
		ObservedAtMs int64  `json:"observed_at_ms"`
	}{r.EventOrdinal, r.ObservedAtMs})
	if err != nil {
		return nil, err
	}
	// Splice: identity fields first, then the receipt's own, as serde's
	// flatten writes them.
	out := append(body[:len(body)-1:len(body)-1], ',')
	return append(out, tail[1:]...), nil
}

func (r *RuntimeReceipt) UnmarshalJSON(data []byte) error {
	var identity RuntimeIdentity
	if err := json.Unmarshal(data, &identity); err != nil {
		return err
	}
	var own struct {
		EventOrdinal *uint64 `json:"event_ordinal"`
		ObservedAtMs *int64  `json:"observed_at_ms"`
	}
	if err := json.Unmarshal(data, &own); err != nil {
		return err
	}
	if own.EventOrdinal == nil {
		return fmt.Errorf("missing field `event_ordinal`")
	}
	if own.ObservedAtMs == nil {
		return fmt.Errorf("missing field `observed_at_ms`")
	}
	*r = RuntimeReceipt{Identity: identity, EventOrdinal: *own.EventOrdinal, ObservedAtMs: *own.ObservedAtMs}
	return nil
}
