// Rust source: mj-core/src/config/layout.rs.
//
// The one place that builds paths under the data and configuration
// directories, and records what `mj migrate` does with each of them.
//
// Only the two current constructors below call dataDir and configDir, so a new
// file under either directory has to get an accessor here, and with it an
// entry in the action tables. The tables and the accessors share one name
// constant per entry, so they cannot drift. Rust enforces the rule with a
// clippy ban; Go enforces it by keeping dataDir and configDir unexported.
//
// Directory layout changes are not made here: this file names what exists.

package core

import (
	"path/filepath"
	"strings"
	"unicode/utf8"
)

// MigrateAction is what `mj migrate` does with a data or configuration entry.
type MigrateAction int

const (
	// MigrateActionCopy copies to the new host (store, keys, checkpoints,
	// config, secrets).
	MigrateActionCopy MigrateAction = iota
	// MigrateActionKeepWithLocalWorkers leaves the entry on the old host
	// beside the fenced store while local sessions live.
	MigrateActionKeepWithLocalWorkers
	// MigrateActionRecreate does not copy; the new host creates its own
	// (host-bound certificates, ControlMaster dir).
	MigrateActionRecreate
	// MigrateActionSkip does not copy (locks, endpoints, sockets, temporary
	// files, caches).
	MigrateActionSkip
	// MigrateActionCopyOptional copies if the user asks (logs, diagnostics,
	// decision logs).
	MigrateActionCopyOptional
)

// ClassificationKind distinguishes the variants of Classification.
type ClassificationKind int

const (
	ClassificationKnown ClassificationKind = iota
	// ClassificationNestedStore is the `instances` directory or one of its
	// children. Each child is a complete store with its own data or
	// configuration layout.
	ClassificationNestedStore
	ClassificationUnknown
)

// Classification is what a relative path under a data or configuration
// directory is. Action is meaningful only for ClassificationKnown.
//
// ClassificationUnknown is any name no code in this tree writes today:
// leftovers from older releases, editor backups such as `config.toml~`, and
// hand-made copies. Migrate's rule for Unknown is to copy it and report it. It
// never drops a name silently, because a user's own files are worse to lose
// than extras are to carry.
type Classification struct {
	Kind   ClassificationKind
	Action MigrateAction
}

func knownClassification(action MigrateAction) Classification {
	return Classification{Kind: ClassificationKnown, Action: action}
}

// Data directory names.
const (
	layoutDatabase               = "mj.sqlite3"
	layoutDatabaseWAL            = "mj.sqlite3-wal"
	layoutDatabaseSHM            = "mj.sqlite3-shm"
	layoutToolDetails            = "tool-details"
	layoutSessions               = "sessions"
	layoutSessionMirrors         = "session-mirrors"
	layoutMirrorArchiveTemp      = "mirror-archive-temp"
	layoutProjects               = "projects"
	layoutConfigRenameJournal    = "config-rename.json"
	layoutInstanceIdentity       = "instance-identity"
	layoutAPIToken               = "api-token"
	layoutPhoneCookieKey         = "phone-cookie-key"
	layoutPhoneCookieRevocations = "phone-cookie-revocations.json"
	layoutWebPushVAPID           = "web-push-vapid.pk8"
	layoutSessionwiki            = "sessionwiki"
	layoutWorkers                = "workers"
	layoutPinnedWorkers          = "pinned"
	layoutWorkerBinaries         = "worker-binaries"
	layoutProfiles               = "profiles"
	layoutViewer                 = "viewer"
	layoutSSH                    = "ssh"
	layoutControllerLock         = "controller.lock"
	layoutDaemonStartLock        = "daemon-start.lock"
	layoutDaemonStoreFenceLock   = "daemon-store-fence.lock"
	layoutDaemonWaiterLock       = "daemon-waiter.lock"
	layoutDaemonLaunchSidecar    = "daemon-launch"
	layoutDaemonLaunches         = "daemon-launches"
	layoutSetupLock              = "setup.lock"
	layoutSetupState             = "setup-state"
	layoutDaemonJSON             = "daemon.json"
	layoutAPIEndpoint            = "api-endpoint.json"
	layoutDaemonContainer        = "daemon-container.json"
	layoutDaemonExits            = "daemon-exits"
	layoutImagePulls             = "image-pulls"
	layoutTerminalUpgrades       = "terminal-upgrades"
	layoutUploads                = "uploads"
	layoutFetchSpool             = "fetch-spool"
	layoutStaging                = "private-staging"
	layoutLegacyStaging          = "staging"
	layoutSnapshotCache          = "snapshot-cache"
	layoutGithubStudent          = "github-student"
	layoutGithubStudentNative    = "github-student-native"
	layoutModels                 = "models"
	layoutMbx                    = "mbx"
	layoutMbxDownload            = "mbx-download"
	layoutMbxReleaseFailures     = "mbx-release-failures.jsonl"
	layoutPowerRankingCache      = "power-ranking-cache.json"
	layoutSessionwikiBuilt       = "sessionwiki-built"
	layoutDaemonLog              = "daemon.log"
	layoutLogs                   = "logs"
	layoutDiagnostics            = "diagnostics"
	layoutJevDecisions           = "jev-decisions"
	// layoutMigrateStage is receiver staging for `mj migrate`; never carried
	// to another host.
	layoutMigrateStage = ".mj-migrate-stage"
	layoutInstances    = instanceDir
)

// SessionMirrorLiveDir is the reserved directory of shared files that
// published mirror manifests reference.
const SessionMirrorLiveDir = "live"

// Configuration directory names.
const (
	layoutConfigTOML     = "config.toml"
	layoutGoJSON         = "go.json"
	layoutConfigTOMLLock = "config.toml.lock"
	layoutGoJSONLock     = "go.json.lock"
	layoutSecretsTOML    = SecretsFile
	layoutEC2            = "ec2"
	layoutClientHints    = "client-hints.json"
)

// Ec2OwnerFile and Ec2OwnerLockFile are host-local ownership metadata under
// `<config_dir>/ec2/` that `mj migrate` skips so a migrated store establishes
// ownership using its destination database path.
const (
	Ec2OwnerFile     = ".owner"
	Ec2OwnerLockFile = ".owner.lock"
)

// layoutCheckpointArchiveSuffix names the checkpoint archive files
// `sessions/` holds.
const layoutCheckpointArchiveSuffix = ".hel.zip"

// layoutCheckpointTemporaryPrefix prefixes the temporary files checkpointing
// writes beside the archives.
const layoutCheckpointTemporaryPrefix = ".hel-checkpoint-"

type layoutEntry struct {
	name   string
	action MigrateAction
}

// dataEntries are the top-level data entries whose action does not depend on
// a deeper name.
var dataEntries = []layoutEntry{
	{layoutDatabase, MigrateActionCopy},
	{layoutDatabaseWAL, MigrateActionCopy},
	{layoutDatabaseSHM, MigrateActionSkip},
	{layoutToolDetails, MigrateActionCopy},
	{layoutProjects, MigrateActionCopy},
	{layoutSessionMirrors, MigrateActionCopy},
	{layoutMirrorArchiveTemp, MigrateActionSkip},
	{layoutConfigRenameJournal, MigrateActionCopy},
	{layoutInstanceIdentity, MigrateActionCopy},
	{layoutAPIToken, MigrateActionCopy},
	{layoutPhoneCookieKey, MigrateActionCopy},
	{layoutPhoneCookieRevocations, MigrateActionCopy},
	{layoutWebPushVAPID, MigrateActionCopy},
	// Contains `index.db`, a SQLite database: copy it only while stopped.
	{layoutSessionwiki, MigrateActionCopy},
	{layoutProfiles, MigrateActionKeepWithLocalWorkers},
	{layoutViewer, MigrateActionRecreate},
	{layoutSSH, MigrateActionRecreate},
	{layoutControllerLock, MigrateActionSkip},
	{layoutDaemonStartLock, MigrateActionSkip},
	{layoutDaemonStoreFenceLock, MigrateActionSkip},
	{layoutDaemonWaiterLock, MigrateActionSkip},
	{layoutDaemonLaunchSidecar, MigrateActionSkip},
	{layoutDaemonLaunches, MigrateActionSkip},
	{layoutSetupLock, MigrateActionSkip},
	{layoutSetupState, MigrateActionSkip},
	{layoutDaemonJSON, MigrateActionSkip},
	{layoutAPIEndpoint, MigrateActionSkip},
	{layoutDaemonContainer, MigrateActionSkip},
	{layoutDaemonExits, MigrateActionSkip},
	{layoutImagePulls, MigrateActionSkip},
	{layoutTerminalUpgrades, MigrateActionSkip},
	{layoutUploads, MigrateActionSkip},
	{layoutFetchSpool, MigrateActionSkip},
	{layoutStaging, MigrateActionSkip},
	{layoutLegacyStaging, MigrateActionSkip},
	{layoutSnapshotCache, MigrateActionSkip},
	{layoutGithubStudent, MigrateActionSkip},
	{layoutGithubStudentNative, MigrateActionSkip},
	{layoutModels, MigrateActionSkip},
	{layoutMbx, MigrateActionSkip},
	{layoutMbxDownload, MigrateActionSkip},
	{layoutMbxReleaseFailures, MigrateActionCopyOptional},
	{layoutPowerRankingCache, MigrateActionSkip},
	{layoutSessionwikiBuilt, MigrateActionSkip},
	{layoutDaemonLog, MigrateActionCopyOptional},
	{layoutLogs, MigrateActionCopyOptional},
	{layoutDiagnostics, MigrateActionCopyOptional},
	{layoutJevDecisions, MigrateActionCopyOptional},
	{layoutMigrateStage, MigrateActionSkip},
	// Legacy leftovers; current code no longer writes these diagnostics.
	{"backups", MigrateActionCopyOptional},
	{"moves", MigrateActionCopyOptional},
	// Legacy caches and log, no longer written by current code.
	{"git-brokers", MigrateActionSkip},
	{"git-seeds", MigrateActionSkip},
	{"update-check.json", MigrateActionSkip},
	{"node.log", MigrateActionSkip},
}

// configEntries are the top-level configuration entries.
var configEntries = []layoutEntry{
	{layoutConfigTOML, MigrateActionCopy},
	{layoutGoJSON, MigrateActionCopy},
	{layoutConfigTOMLLock, MigrateActionSkip},
	{layoutGoJSONLock, MigrateActionSkip},
	{layoutSecretsTOML, MigrateActionCopy},
	{layoutProfiles, MigrateActionCopy},
	{layoutEC2, MigrateActionCopy},
	{layoutClientHints, MigrateActionCopy},
}

// layoutNames is the relative path's components, each a normal UTF-8 name.
// ok is false when the path is empty, absolute, climbs out of the directory,
// or is not UTF-8 within the first count components. Like Rust's
// Path::components, empty components and `.` after the first component are
// skipped; a leading `.` is a current-directory component, not a normal name.
func layoutNames(relative string, count int) ([]string, bool) {
	if relative == "" || filepath.IsAbs(relative) || filepath.VolumeName(relative) != "" ||
		strings.HasPrefix(filepath.ToSlash(relative), "/") {
		return nil, false
	}
	var names []string
	for _, part := range layoutComponents(relative) {
		if len(names) == count {
			break
		}
		if !layoutNormalName(part) {
			return nil, false
		}
		names = append(names, part)
	}
	if len(names) == 0 {
		return nil, false
	}
	return names, true
}

// layoutComponents splits a relative path as Rust's Path::components does:
// empty components are dropped, and so is `.` except as the first component.
func layoutComponents(relative string) []string {
	var components []string
	for index, part := range strings.Split(filepath.ToSlash(relative), "/") {
		if part == "" || (part == "." && index != 0) {
			continue
		}
		components = append(components, part)
	}
	return components
}

// layoutNormalName reports whether a component is Rust's Component::Normal
// with UTF-8 text.
func layoutNormalName(part string) bool {
	return part != "." && part != ".." && utf8.ValidString(part)
}

func layoutLookup(table []layoutEntry, name string) Classification {
	for _, entry := range table {
		if entry.name == name {
			return knownClassification(entry.action)
		}
	}
	return Classification{Kind: ClassificationUnknown}
}

// ClassifyDataEntry classifies a path relative to a data directory.
//
// `workers/`, `sessions/` and `instances/` mix classes, so the second path
// component decides. The bare directory name returns what most of its
// children are: `workers` and `sessions` classify as their default child, and
// a caller that cares walks the children. Unknown names are Unknown; see
// Classification for migrate's rule.
func ClassifyDataEntry(relative string) Classification {
	names, ok := layoutNames(relative, 2)
	if !ok {
		return Classification{Kind: ClassificationUnknown}
	}
	first := names[0]
	second, hasSecond := "", len(names) > 1
	if hasSecond {
		second = names[1]
	}
	switch {
	case first == layoutInstances:
		return Classification{Kind: ClassificationNestedStore}
	case first == layoutWorkers && hasSecond && (second == layoutPinnedWorkers || second == layoutWorkerBinaries):
		return knownClassification(MigrateActionSkip)
	case first == layoutWorkers:
		// Everything else under `workers/` is one session's worker root.
		return knownClassification(MigrateActionKeepWithLocalWorkers)
	case first == layoutSessions && !hasSecond:
		return knownClassification(MigrateActionCopy)
	case first == layoutSessions && strings.HasPrefix(second, layoutCheckpointTemporaryPrefix):
		return knownClassification(MigrateActionSkip)
	case first == layoutSessions && strings.HasSuffix(second, layoutCheckpointArchiveSuffix):
		return knownClassification(MigrateActionCopy)
	case first == layoutSessions:
		// The tombstone prevents a late upload from recreating deleted
		// attachments.
		third, ok := layoutThirdName(relative)
		switch {
		case !ok || third == AttachmentDir || third == "attachments.deleted":
			return knownClassification(MigrateActionCopy)
		case third == "attachments.lock":
			return knownClassification(MigrateActionSkip)
		}
		return Classification{Kind: ClassificationUnknown}
	default:
		return layoutLookup(dataEntries, first)
	}
}

// layoutThirdName is the third component when it is a normal UTF-8 name. ok
// is false when there is no third component or it is not a normal name.
func layoutThirdName(relative string) (string, bool) {
	components := layoutComponents(relative)
	if len(components) < 3 || !layoutNormalName(components[2]) {
		return "", false
	}
	return components[2], true
}

// ClassifyConfigEntry classifies a path relative to a configuration
// directory. See ClassifyDataEntry.
func ClassifyConfigEntry(relative string) Classification {
	// Two names, as Rust's leading_names reads them: a second component
	// that is not a normal UTF-8 name makes the entry Unknown too.
	names, ok := layoutNames(relative, 2)
	if !ok {
		return Classification{Kind: ClassificationUnknown}
	}
	if names[0] == layoutInstances {
		return Classification{Kind: ClassificationNestedStore}
	}
	if names[0] == layoutEC2 && len(names) > 1 && (names[1] == Ec2OwnerFile || names[1] == Ec2OwnerLockFile) {
		return knownClassification(MigrateActionSkip)
	}
	return layoutLookup(configEntries, names[0])
}

// DataLayout is every path under one data directory.
type DataLayout struct {
	root string
}

// CurrentDataLayout is the data directory this process uses: MJ_DATA_DIR,
// else the instance's or the default location.
func CurrentDataLayout() DataLayout { return DataLayout{root: dataDir()} }

// DataLayoutAt is a layout rooted at root, for a store at a path other than
// this process's own.
func DataLayoutAt(root string) DataLayout { return DataLayout{root: root} }

func (l DataLayout) Root() string { return l.root }

func (l DataLayout) entry(name string) string { return filepath.Join(l.root, name) }

func (l DataLayout) Database() string       { return l.entry(layoutDatabase) }
func (l DataLayout) DatabaseWAL() string    { return l.entry(layoutDatabaseWAL) }
func (l DataLayout) DatabaseSHM() string    { return l.entry(layoutDatabaseSHM) }
func (l DataLayout) ToolDetailsDir() string { return l.entry(layoutToolDetails) }

// SessionsDir holds checkpoint archives, and one directory per session for
// attachments.
func (l DataLayout) SessionsDir() string { return l.entry(layoutSessions) }

func (l DataLayout) SessionAttachmentsDir(sessionID string) string {
	return filepath.Join(l.SessionsDir(), sessionID, AttachmentDir)
}

// SessionMirrorBuildDir is one published build of a session's live mirror.
func (l DataLayout) SessionMirrorBuildDir(sessionID string, buildDir string) string {
	return filepath.Join(l.entry(layoutSessionMirrors), sessionID, buildDir)
}

// MirrorArchiveTempDir holds the transient archives synthesized from session
// mirrors; never carried to another host.
func (l DataLayout) MirrorArchiveTempDir() string   { return l.entry(layoutMirrorArchiveTemp) }
func (l DataLayout) ProjectsDir() string            { return l.entry(layoutProjects) }
func (l DataLayout) ConfigRenameJournal() string    { return l.entry(layoutConfigRenameJournal) }
func (l DataLayout) InstanceIdentity() string       { return l.entry(layoutInstanceIdentity) }
func (l DataLayout) APIToken() string               { return l.entry(layoutAPIToken) }
func (l DataLayout) PhoneCookieKey() string         { return l.entry(layoutPhoneCookieKey) }
func (l DataLayout) PhoneCookieRevocations() string { return l.entry(layoutPhoneCookieRevocations) }
func (l DataLayout) WebPushVAPID() string           { return l.entry(layoutWebPushVAPID) }
func (l DataLayout) SessionwikiDir() string         { return l.entry(layoutSessionwiki) }

// WorkersDir holds per-session worker roots (`<workers>/<session-id>`) and
// the pinned worker binary cache.
func (l DataLayout) WorkersDir() string { return l.entry(layoutWorkers) }

func (l DataLayout) PinnedWorkersDir() string {
	return filepath.Join(l.WorkersDir(), layoutPinnedWorkers)
}

// WorkerRoot is one session's local worker root.
func (l DataLayout) WorkerRoot(sessionID string) string {
	return filepath.Join(l.WorkersDir(), sessionID)
}

// ProfilesDir holds per-session nested harness homes of local workers.
func (l DataLayout) ProfilesDir() string { return l.entry(layoutProfiles) }

// ProfileRoot is the session's directory in ProfilesDir: where a harness with
// an XDG-nested home keeps that home.
func (l DataLayout) ProfileRoot(sessionID string) string {
	return filepath.Join(l.ProfilesDir(), sessionID)
}

// BareProfileRoot is the per-session directory that holds the staged harness
// home of a bare worker that keeps this layout (on this machine, or on an SSH
// host-bare host) and whose worker root is workerRoot: `profile` in the
// worker root, or, for a harness with an XDG-nested home, the session's
// ProfileRoot outside it.
func (l DataLayout) BareProfileRoot(workerRoot, sessionID string, kind HarnessKind) string {
	if kind.NestedHome() {
		return l.ProfileRoot(sessionID)
	}
	return Text(Join(workerRoot, "profile"))
}

func (l DataLayout) ViewerDir() string            { return l.entry(layoutViewer) }
func (l DataLayout) SSHDir() string               { return l.entry(layoutSSH) }
func (l DataLayout) ControllerLock() string       { return l.entry(layoutControllerLock) }
func (l DataLayout) DaemonStartLock() string      { return l.entry(layoutDaemonStartLock) }
func (l DataLayout) DaemonStoreFenceLock() string { return l.entry(layoutDaemonStoreFenceLock) }
func (l DataLayout) DaemonLaunchesDir() string    { return l.entry(layoutDaemonLaunches) }
func (l DataLayout) DaemonLaunchLock(id string) string {
	return filepath.Join(l.DaemonLaunchesDir(), "launch-"+id+".lock")
}
func (l DataLayout) DaemonLaunchWaiterLock(id string) string {
	return filepath.Join(l.DaemonLaunchesDir(), "launch-"+id+".waiter.lock")
}
func (l DataLayout) DaemonLaunchSidecar() string    { return l.entry(layoutDaemonLaunchSidecar) }
func (l DataLayout) SetupLock() string              { return l.entry(layoutSetupLock) }
func (l DataLayout) SetupState() string             { return l.entry(layoutSetupState) }
func (l DataLayout) DaemonJSON() string             { return l.entry(layoutDaemonJSON) }
func (l DataLayout) APIEndpoint() string            { return l.entry(layoutAPIEndpoint) }
func (l DataLayout) DaemonContainer() string        { return l.entry(layoutDaemonContainer) }
func (l DataLayout) DaemonExitsDir() string         { return l.entry(layoutDaemonExits) }
func (l DataLayout) ImagePullsDir() string          { return l.entry(layoutImagePulls) }
func (l DataLayout) TerminalUpgradesDir() string    { return l.entry(layoutTerminalUpgrades) }
func (l DataLayout) UploadsDir() string             { return l.entry(layoutUploads) }
func (l DataLayout) FetchSpoolDir() string          { return l.entry(layoutFetchSpool) }
func (l DataLayout) SnapshotCacheDir() string       { return l.entry(layoutSnapshotCache) }
func (l DataLayout) GithubStudentNativeDir() string { return l.entry(layoutGithubStudentNative) }
func (l DataLayout) ModelsDir() string              { return l.entry(layoutModels) }
func (l DataLayout) MbxDir() string                 { return l.entry(layoutMbx) }
func (l DataLayout) MbxDownloadDir() string         { return l.entry(layoutMbxDownload) }
func (l DataLayout) MbxReleaseFailures() string     { return l.entry(layoutMbxReleaseFailures) }
func (l DataLayout) PowerRankingCache() string      { return l.entry(layoutPowerRankingCache) }
func (l DataLayout) SessionwikiBuilt() string       { return l.entry(layoutSessionwikiBuilt) }
func (l DataLayout) DaemonLog() string              { return l.entry(layoutDaemonLog) }
func (l DataLayout) LogsDir() string                { return l.entry(layoutLogs) }
func (l DataLayout) DiagnosticsDir() string         { return l.entry(layoutDiagnostics) }
func (l DataLayout) JevDecisionsDir() string        { return l.entry(layoutJevDecisions) }

// StagingDir holds this instance's short-lived files and directories that can
// carry credentials or a person's voice; see CreateSecretStaging.
func (l DataLayout) StagingDir() string { return l.entry(layoutStaging) }

// LegacyStagingDir is for inspecting numeric directories only. Older daemons
// sweep every entry here without checking its owner or lease.
func (l DataLayout) LegacyStagingDir() string { return l.entry(layoutLegacyStaging) }

// MigrateStage is where `mj migrate-receive` stages an incoming store before
// publication.
func (l DataLayout) MigrateStage() string { return l.entry(layoutMigrateStage) }

// InstancesDir holds named instances under the default data directory; each
// child is a complete store.
func (l DataLayout) InstancesDir() string { return l.entry(layoutInstances) }

// ConfigLayout is every path under one configuration directory.
type ConfigLayout struct {
	root string
}

// CurrentConfigLayout is the configuration directory this process uses:
// MJ_CONFIG_DIR, else the instance's or the default location.
func CurrentConfigLayout() ConfigLayout { return ConfigLayout{root: configDir()} }

func ConfigLayoutAt(root string) ConfigLayout { return ConfigLayout{root: root} }

func (l ConfigLayout) Root() string { return l.root }

func (l ConfigLayout) entry(name string) string { return filepath.Join(l.root, name) }

func (l ConfigLayout) ConfigTOML() string  { return l.entry(layoutConfigTOML) }
func (l ConfigLayout) GoJSON() string      { return l.entry(layoutGoJSON) }
func (l ConfigLayout) SecretsTOML() string { return l.entry(layoutSecretsTOML) }

// ProfilesDir holds managed harness profile homes, one per profile id.
func (l ConfigLayout) ProfilesDir() string { return l.entry(layoutProfiles) }

func (l ConfigLayout) EC2Dir() string      { return l.entry(layoutEC2) }
func (l ConfigLayout) ClientHints() string { return l.entry(layoutClientHints) }

// InstancesDir holds named instances under the default configuration
// directory.
func (l ConfigLayout) InstancesDir() string { return l.entry(layoutInstances) }
