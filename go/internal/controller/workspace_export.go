package controller

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/BrokkAi/mjolnir/go/internal/checkpoint"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

var exportSyncDir = core.SyncDirectory

// Opened for writing because FlushFileBuffers requires write access on Windows.
func syncExportFile(path string) error {
	f, err := os.OpenFile(path, os.O_WRONLY, 0)
	if err != nil {
		return err
	}
	return errors.Join(f.Sync(), f.Close())
}

type WorkspaceExportOptions struct {
	Workspace, DestInstance, DestDataDir *string
	Remove                               bool
	OnStoppingDaemon                     func()
}

type WorkspaceExportResult struct {
	WorkspaceID           string   `json:"workspace_id"`
	WorkspaceName         string   `json:"workspace_name"`
	SourceDataDir         string   `json:"source_data_dir"`
	DestDataDir           string   `json:"dest_data_dir"`
	DestDatabasePath      string   `json:"dest_database_path"`
	DestInstance          *string  `json:"dest_instance"`
	OperationalSessions   int      `json:"operational_sessions"`
	HistoryOnlySessions   int      `json:"history_only_sessions"`
	ToolDetailFiles       int      `json:"tool_detail_files"`
	CheckpointArchives    int      `json:"checkpoint_archives"`
	AttachmentSessions    int      `json:"attachment_sessions"`
	MirrorSessions        int      `json:"mirror_sessions"`
	RemovedFromSource     bool     `json:"removed_from_source"`
	WorkspaceRemoved      bool     `json:"workspace_removed"`
	SourceDaemonRestarted bool     `json:"source_daemon_restarted"`
	DataDirOverrideActive bool     `json:"data_dir_override_active"`
	CleanupWarnings       []string `json:"cleanup_warnings"`
}

func exportAbsent(path string) error {
	_, err := os.Lstat(path)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	return fmt.Errorf("workspace export conflicts with existing %s", path)
}

func checkExportMetadata(d core.DataLayout) error {
	db := d.Database()
	for _, path := range []string{db, d.DatabaseWAL(), d.DatabaseSHM(), db + "-journal", d.DaemonJSON(), d.APIEndpoint(), d.DaemonContainer()} {
		if err := exportAbsent(path); err != nil {
			return err
		}
	}
	return nil
}
func checkExportDestination(d core.DataLayout) error {
	if err := checkExportMetadata(d); err != nil {
		return err
	}
	for _, path := range []string{d.SessionsDir(), d.ToolDetailsDir(), d.SessionMirrorBuildDir("", "")} {
		if err := exportAbsent(path); err != nil {
			return err
		}
	}
	return nil
}

func inspectExport(src core.DataLayout, id string, remove bool) (*store.WorkspaceExportPlan, error) {
	c, err := store.OpenConnectionReadOnly(src.Database())
	if err != nil {
		return nil, err
	}
	defer c.Close()
	return store.InspectWorkspaceExport(c, src, id, remove)
}

// ExportWorkspace returns a non-nil result once the destination database is published,
// even if source removal or daemon restart subsequently fails.
func ExportWorkspace(ctx context.Context, o WorkspaceExportOptions, daemon MigrationDaemonControl) (result *WorkspaceExportResult, err error) {
	if (o.DestInstance == nil) == (o.DestDataDir == nil) {
		return nil, errors.New("specify exactly one destination instance or data directory")
	}
	if daemon == nil {
		return nil, errors.New("workspace export requires daemon control")
	}
	src := core.CurrentDataLayout()
	var dst core.DataLayout
	if o.DestInstance != nil {
		dst, err = core.NamedInstanceDataLayout(*o.DestInstance)
		if err != nil {
			return nil, err
		}
	} else {
		if *o.DestDataDir == "" {
			return nil, errors.New("empty destination data directory")
		}
		dst = core.DataLayoutAt(core.ResolveParentSteps(*o.DestDataDir))
	}
	dstRoot, err := resolveExportRoot(dst.Root())
	if err != nil {
		return nil, err
	}
	dst = core.DataLayoutAt(dstRoot)
	cfg, err := core.ConfigLoad()
	if err != nil {
		return nil, err
	}
	if cfg.Daemon.Runtime == core.DaemonRuntimeSsh {
		return nil, errors.New("run workspace export on the daemon host")
	}
	if cfg.Daemon.Runtime == core.DaemonRuntimePodman || cfg.Daemon.Runtime == core.DaemonRuntimeDocker || daemon.DaemonConfiguredForContainer(ctx) {
		return nil, errors.New("container-hosted daemons cannot export workspaces")
	}
	for _, l := range []core.DataLayout{src, dst} {
		if err := core.EnsureMayControlStore(l.Root(), "export a workspace"); err != nil {
			return nil, err
		}
	}
	if err := core.SameOrOverlappingStoreDirs(src.Root(), dst.Root()); err != nil {
		return nil, err
	}
	if err := exportAbsent(src.ConfigRenameJournal()); err != nil {
		return nil, err
	}
	if err := preflightExportDestination(dst); err != nil {
		return nil, err
	}
	rev, err := store.ReadSchemaStateAt(src.Database())
	if err != nil {
		return nil, err
	}
	var ws core.WorkspaceRecord
	if rev == store.StoreSchemaVersion {
		ws, err = store.ResolveWorkspaceExportTarget(src.Database(), o.Workspace)
		if err != nil {
			return nil, err
		}
		if _, err := inspectExport(src, ws.ID, o.Remove); err != nil {
			return nil, err
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	_, override := core.EnvOverride("DATA_DIR")
	r := &WorkspaceExportResult{
		WorkspaceID: ws.ID, WorkspaceName: ws.Name, SourceDataDir: src.Root(),
		DestInstance: o.DestInstance, DestDataDir: dst.Root(), DestDatabasePath: dst.Database(),
		DataDirOverrideActive: override, CleanupWarnings: []string{},
	}
	ancestorsToSync, err := exportAncestors(dst.Root())
	if err != nil {
		return nil, err
	}
	if err := core.CreateOwnerOnlyDirectory(dst.Root()); err != nil {
		return nil, err
	}
	var locks []*core.FileLock
	var guard any
	var stopped bool
	defer func() {
		for _, lock := range slices.Backward(locks) {
			lock.Drop()
		}
		if stopped {
			restart := daemon.ConnectOrStartHolding(context.WithoutCancel(ctx), guard)
			r.SourceDaemonRestarted = restart == nil
			if restart != nil {
				err = errors.Join(err, fmt.Errorf("restart source daemon: %w", restart))
			}
		}
		if g, ok := guard.(interface{ Drop() }); ok {
			g.Drop()
		}
	}()
	lockStore := func(l core.DataLayout, start bool) error {
		paths := []string{l.DaemonStoreFenceLock()}
		if start {
			paths = append([]string{l.DaemonStartLock()}, paths...)
		}
		for _, path := range paths {
			lock, ok, e := core.TryAcquireFileLock(path)
			if e != nil {
				return e
			}
			if !ok {
				return fmt.Errorf("store busy: %s", path)
			}
			locks = append(locks, lock)
		}
		lock, e := AcquireMigrationLockAt(l.Root())
		if e == nil {
			locks = append(locks, lock)
		}
		return e
	}
	if err = lockStore(dst, true); err != nil {
		return nil, err
	}
	if _, err = recoverInterruptedDestinationPublish(dst); err != nil {
		return nil, err
	}
	if err = checkExportDestination(dst); err != nil {
		return nil, err
	}
	guard, err = daemon.AcquireStartGuard(ctx, src.DaemonStartLock())
	if err != nil {
		return nil, err
	}
	if _, e := os.Stat(src.DaemonJSON()); e == nil && o.OnStoppingDaemon != nil {
		o.OnStoppingDaemon()
	}
	stopped, err = daemon.StopInstanceHolding(ctx, guard, false)
	if err != nil {
		return nil, err
	}
	if err = ctx.Err(); err != nil {
		return nil, err
	}
	if err = lockStore(src, false); err != nil {
		return nil, err
	}
	if err = exportAbsent(src.ConfigRenameJournal()); err != nil {
		return nil, err
	}
	sourceFence, err := store.ReadStoreFenceFile(src.Database())
	if err != nil {
		return nil, err
	}
	if sourceFence != nil {
		return nil, errors.New("source store fenced for migration")
	}
	if err = store.VerifyWritableSchemaAt(src.Database()); err != nil {
		return nil, err
	}
	if ws.ID == "" {
		ws, err = store.ResolveWorkspaceExportTarget(src.Database(), o.Workspace)
		if err != nil {
			return nil, err
		}
		r.WorkspaceID = ws.ID
		r.WorkspaceName = ws.Name
	}
	if err = reconcileExportCleanup(src); err != nil {
		return nil, err
	}
	p, err := inspectExport(src, ws.ID, o.Remove)
	if err != nil {
		return nil, err
	}
	r.OperationalSessions = len(p.OperationalSessions)
	r.HistoryOnlySessions = len(p.HistoryOnlySessions)
	dir, err := os.MkdirTemp(dst.Root(), exportStagePrefix)
	if err != nil {
		return nil, err
	}
	var published bool
	defer func() {
		if !published {
			err = errors.Join(err, os.RemoveAll(dir))
		}
	}()
	if err = writeExportStageOwner(dst, dir); err != nil {
		return nil, err
	}
	stage := core.DataLayoutAt(dir)
	if err = stageDestinationIdentity(src, dst, stage); err != nil {
		return nil, err
	}
	intent, err := stageWorkspace(ctx, src, stage, p, r, o.Remove)
	if err != nil {
		return nil, err
	}
	if err = ctx.Err(); err != nil {
		return nil, err
	}
	published, err = publishWorkspace(stage, dst, ancestorsToSync)
	if !published {
		return nil, err
	}
	if err != nil {
		return r, fmt.Errorf("published %s but failed to sync destination: %w", dst.Root(), err)
	}
	if o.Remove {
		if err = ctx.Err(); err != nil {
			return r, fmt.Errorf("destination published at %s, source removal cancelled: %w", dst.Root(), err)
		}
		if err = removeExport(src, p, intent, r); err != nil {
			return r, fmt.Errorf("destination published at %s, source purge failed: %w", dst.Root(), err)
		}
	}
	return r, nil
}

type exportCleanup struct {
	SessionIDs, OperationalSessions, ManagedArchives, ToolDetails, AttachmentSessions, MirrorSessions []string
}

func copyExportFile(root, dest, rel string) error {
	if !filepath.IsLocal(rel) || filepath.Clean(rel) != filepath.FromSlash(rel) {
		return fmt.Errorf("invalid export path %q", rel)
	}
	parent, name := filepath.Split(rel)
	src, err := core.ConfinedDirOpenRoot(root)
	if err != nil {
		return err
	}
	if src == nil {
		return fmt.Errorf("%s: %w", root, os.ErrNotExist)
	}
	defer src.Close() //nolint:errcheck // read only
	if parent != "" {
		sub, e := src.OpenDir(filepath.Clean(parent))
		if e != nil {
			return e
		}
		if sub == nil {
			return fmt.Errorf("%s: %w", rel, os.ErrNotExist)
		}
		defer sub.Close() //nolint:errcheck // read only
		src = sub
	}
	dst, err := core.ConfinedDirCreateRoot(filepath.Join(dest, parent))
	if err != nil {
		return err
	}
	defer dst.Close() //nolint:errcheck // CopyRegularFileTo syncs before returning
	return src.CopyRegularFileTo(name, dst)
}

func stageWorkspace(ctx context.Context, src, stage core.DataLayout, p *store.WorkspaceExportPlan, r *WorkspaceExportResult, remove bool) (*exportCleanup, error) {
	i := &exportCleanup{SessionIDs: p.SessionIDs, OperationalSessions: p.OperationalSessions}
	for id, bound := range p.ToolDetailBounds {
		name := id + ".mjtd"
		err := copyExportFile(src.ToolDetailsDir(), stage.ToolDetailsDir(), name)
		if bound == 0 && errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, err
		}
		f, err := os.Stat(filepath.Join(stage.ToolDetailsDir(), name))
		if err != nil {
			return nil, err
		}
		if f.Size() < bound {
			return nil, fmt.Errorf("truncated %s: need %d bytes", name, bound)
		}
		i.ToolDetails = append(i.ToolDetails, name)
	}
	r.ToolDetailFiles = len(i.ToolDetails)
	rewrites := map[string]string{}
	for _, cp := range p.Checkpoints {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		name := filepath.Base(cp.Path)
		if cp.Managed {
			if err := core.RejectSymlinks(src.SessionsDir(), name, false); err != nil {
				return nil, err
			}
			i.ManagedArchives = append(i.ManagedArchives, name)
		} else {
			name = fmt.Sprintf("%s-%d-archive-%x.hel.zip", cp.SessionID, cp.Frontier, exportNonce())
		}
		// Legacy rows can still contain absolute paths into the source store.
		// A loose generation has no row and cannot choose its session's rewrite.
		if cp.SHA256 != "" {
			rewrites[cp.SessionID] = name
		}
		if err := copyExportArchive(cp, filepath.Join(stage.SessionsDir(), name)); err != nil {
			return nil, err
		}
		r.CheckpointArchives++
	}
	for _, id := range p.OperationalSessions {
		if err := core.RejectSymlinks(src.SessionsDir(), id, true); err != nil {
			return nil, err
		}
		if _, err := os.Lstat(src.SessionAttachmentsDir(id)); os.IsNotExist(err) {
			continue
		} else if err != nil {
			return nil, err
		}
		a, err := core.AttachmentStoreControllerAt(src, id)
		if err != nil {
			return nil, err
		}
		n, deleted, err := a.CopyArtifactsTo(stage.SessionAttachmentsDir(id))
		if err != nil {
			return nil, err
		}
		if !deleted && n > 0 {
			i.AttachmentSessions = append(i.AttachmentSessions, id)
		}
	}
	r.AttachmentSessions = len(i.AttachmentSessions)
	for _, m := range p.Mirrors {
		if err := stageExportMirror(src, stage, m); err != nil {
			return nil, fmt.Errorf("mirror %s: %w", m.SessionID, err)
		}
		i.MirrorSessions = append(i.MirrorSessions, m.SessionID)
	}
	r.MirrorSessions = len(i.MirrorSessions)
	_, err := store.ExportWorkspaceDatabase(src.Database(), stage.Database(), p, rewrites, remove)
	return i, err
}

func exportNonce() []byte { var b [16]byte; rand.Read(b[:]); return b[:] }

func copyExportArchive(cp store.WorkspaceExportCheckpoint, dest string) error {
	info, err := os.Lstat(cp.Path)
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("checkpoint %s is not a regular file", cp.Path)
	}
	src, err := os.Open(cp.Path)
	if err != nil {
		return err
	}
	defer src.Close() //nolint:errcheck // read only
	opened, err := src.Stat()
	if err != nil {
		return err
	}
	if !os.SameFile(info, opened) {
		return fmt.Errorf("checkpoint changed while opening %s", cp.Path)
	}
	if err = core.CreateOwnerOnlyDirectory(filepath.Dir(dest)); err != nil {
		return err
	}
	out, err := os.OpenFile(dest, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return err
	}
	h := sha256.New()
	_, err = io.Copy(io.MultiWriter(out, h), src)
	if err == nil {
		err = out.Sync()
	}
	if err = errors.Join(err, out.Close()); err != nil {
		return err
	}
	if cp.SHA256 != "" && !strings.EqualFold(cp.SHA256, fmt.Sprintf("%x", h.Sum(nil))) {
		return fmt.Errorf("checkpoint SHA-256 mismatch: %s", cp.Path)
	}
	return exportSyncDir(filepath.Dir(dest))
}

func stageExportMirror(src, stage core.DataLayout, m store.SessionMirrorRecord) error {
	raw, _, err := m.ReadManifestAt(src)
	if err != nil {
		return err
	}
	var manifest checkpoint.Manifest
	if err = json.Unmarshal(raw, &manifest); err != nil {
		return err
	}
	if err = core.ValidateWorkerRootFileName(m.BuildDir); err != nil {
		return err
	}
	root := src.SessionMirrorBuildDir(m.SessionID, "")
	dest := stage.SessionMirrorBuildDir(m.SessionID, "")
	if err = core.RejectSymlinks(src.SessionMirrorBuildDir("", ""), m.SessionID, true); err != nil {
		return err
	}
	err = copyExportFile(root, dest, filepath.Join(m.BuildDir, "manifest.json"))
	if err != nil && !(m.LegacyManifestJSON != "" && errors.Is(err, os.ErrNotExist)) {
		return err
	}
	copied := map[string]bool{}
	copyStorage := func(storage string) error {
		if copied[storage] {
			return nil
		}
		copied[storage] = true
		return copyExportFile(root, dest, storage)
	}
	for _, f := range manifest.Files {
		if err = copyStorage(f.Storage); err != nil {
			return err
		}
		for _, patch := range f.Patches {
			if err = copyStorage(patch.Storage); err != nil {
				return err
			}
		}
	}
	return checkpoint.ValidatePublishedFiles(dest, &manifest)
}

const (
	exportStagePrefix    = ".mj-workspace-export-stage."
	exportStageOwnerFile = ".mj-export-stage-owner.json"
	exportPublishPrefix  = ".mj-export-publish."
)

type exportStageOwner struct {
	DestRoot string `json:"dest_root"`
}

type exportPublishManifest struct {
	StageDir   string
	OwnedPaths []string
}

func resolveExportRoot(root string) (string, error) {
	abs, err := filepath.Abs(core.ResolveParentSteps(root))
	if err != nil {
		return "", err
	}
	tail := ""
	for cur := abs; ; cur = filepath.Dir(cur) {
		resolved, err := filepath.EvalSymlinks(cur)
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

func readStoreIdentity(l core.DataLayout) (string, bool, error) {
	info, err := os.Lstat(l.InstanceIdentity())
	if errors.Is(err, os.ErrNotExist) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
		return "", false, fmt.Errorf("%s must be a regular file", l.InstanceIdentity())
	}
	body, err := os.ReadFile(l.InstanceIdentity())
	if err != nil {
		return "", false, err
	}
	text := strings.TrimSpace(string(body))
	if err := core.ValidateID("instance identity", text); err != nil {
		return "", false, fmt.Errorf("%s: %w", l.InstanceIdentity(), err)
	}
	return text, true, nil
}

// stageDestinationIdentity guarantees the destination store starts with a
// worker ownership identity distinct from the source, even when MJ_DATA_DIR
// and --dest-instance share the same instance name.
func stageDestinationIdentity(src, dst, stage core.DataLayout) error {
	forbidden := map[string]bool{
		core.LegacyInstanceIdentityFor("", src.Root()): true,
	}
	if resolvedSrc, err := resolveExportRoot(src.Root()); err == nil {
		forbidden[core.LegacyInstanceIdentityFor("", resolvedSrc)] = true
	}
	if srcID, ok, err := readStoreIdentity(src); err != nil {
		return err
	} else if ok {
		forbidden[srcID] = true
	}
	if srcInstance, ok := core.InstanceName(); ok && srcInstance != "" {
		forbidden[srcInstance] = true
		forbidden[core.LegacyInstanceIdentityFor(srcInstance, src.Root())] = true
	}
	if dstID, exists, err := readStoreIdentity(dst); err != nil {
		return err
	} else if exists {
		if forbidden[dstID] {
			return fmt.Errorf("destination already carries source worker ownership identity %q", dstID)
		}
		return nil
	}
	for {
		var random [8]byte
		if _, err := rand.Read(random[:]); err != nil {
			return err
		}
		seed := core.LowerHex(random[:])
		if !forbidden[seed] {
			return core.AtomicWrite(stage.InstanceIdentity(), []byte(seed))
		}
	}
}

func writeExportStageOwner(dst core.DataLayout, stageDir string) error {
	destRoot, err := resolveExportRoot(dst.Root())
	if err != nil {
		return err
	}
	data, err := json.Marshal(exportStageOwner{DestRoot: destRoot})
	if err != nil {
		return err
	}
	return core.AtomicWrite(filepath.Join(stageDir, exportStageOwnerFile), data)
}

func isOwnedExportStageDir(dst core.DataLayout, name string) (bool, error) {
	if err := core.RejectSymlinks(dst.Root(), name, true); err != nil {
		return false, err
	}
	stageDir := filepath.Join(dst.Root(), name)
	stageLayout := core.DataLayoutAt(stageDir)
	for _, live := range []string{stageLayout.ControllerLock(), stageLayout.DaemonJSON(), stageLayout.APIEndpoint(), stageLayout.DaemonContainer()} {
		if _, err := os.Lstat(live); err == nil {
			return false, nil
		} else if !os.IsNotExist(err) {
			return false, err
		}
	}
	if err := core.RejectSymlinks(stageDir, exportStageOwnerFile, true); err != nil {
		return false, err
	}
	data, err := os.ReadFile(filepath.Join(stageDir, exportStageOwnerFile))
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	var owner exportStageOwner
	if err := json.Unmarshal(data, &owner); err != nil || owner.DestRoot == "" {
		return false, nil
	}
	wantRoot, err := resolveExportRoot(dst.Root())
	if err != nil {
		return false, err
	}
	return owner.DestRoot == wantRoot, nil
}

func exportRecoveryEntries(dst core.DataLayout) (markers, stages []string, err error) {
	entries, err := os.ReadDir(dst.Root())
	if os.IsNotExist(err) {
		return nil, nil, nil
	}
	if err != nil {
		return nil, nil, err
	}
	for _, entry := range entries {
		name := entry.Name()
		switch {
		case strings.HasPrefix(name, exportPublishPrefix) && strings.HasSuffix(name, ".json"):
			if !entry.Type().IsRegular() {
				return nil, nil, fmt.Errorf("invalid publication manifest %s", name)
			}
			markers = append(markers, filepath.Join(dst.Root(), name))
		case strings.HasPrefix(name, exportStagePrefix) && entry.Type().IsDir():
			stages = append(stages, name)
		}
	}
	return markers, stages, nil
}

func exportPublishMarkers(dst core.DataLayout) ([]string, error) {
	markers, _, err := exportRecoveryEntries(dst)
	return markers, err
}

func preflightExportDestination(dst core.DataLayout) error {
	if conflict := checkExportDestination(dst); conflict != nil {
		markers, err := exportPublishMarkers(dst)
		if err != nil {
			return err
		}
		if len(markers) == 0 {
			return conflict
		}
		// A marker can also outlive a completed publication. Only the locked
		// recovery pass may decide which files survived.
	}
	return nil
}

// RecoverDestinationExportOnStartup shares publication recovery with
// ExportWorkspace so daemon startup never initializes an empty database
// over an interrupted workspace export.
func RecoverDestinationExportOnStartup() error {
	incomplete, err := recoverInterruptedDestinationPublish(core.CurrentDataLayout())
	if err != nil {
		return err
	}
	if incomplete {
		return errors.New("cleaned up an interrupted workspace export for this instance; retry mj workspaces export to populate it, or start the instance again to create an empty store")
	}
	return nil
}

func recoverInterruptedDestinationPublish(dst core.DataLayout) (recoveredIncomplete bool, err error) {
	resolvedDst, err := resolveExportRoot(dst.Root())
	if err != nil {
		return false, err
	}
	dst = core.DataLayoutAt(resolvedDst)
	markers, stages, err := exportRecoveryEntries(dst)
	if err != nil || (len(markers) == 0 && len(stages) == 0) {
		return false, err
	}
	_, err = os.Lstat(dst.Database())
	if err != nil && !os.IsNotExist(err) {
		return false, err
	}
	published := err == nil
	if !published {
		if err = checkExportMetadata(dst); err != nil {
			return false, err
		}
	}
	identityName := filepath.Base(dst.InstanceIdentity())
	for _, marker := range markers {
		data, e := os.ReadFile(marker)
		if e != nil {
			return false, e
		}
		var m exportPublishManifest
		if e = json.Unmarshal(data, &m); e != nil {
			return false, fmt.Errorf("read %s: %w", marker, e)
		}
		if !strings.HasPrefix(m.StageDir, exportStagePrefix) || core.ValidateWorkerRootFileName(m.StageDir) != nil {
			return false, fmt.Errorf("invalid export stage %q", m.StageDir)
		}
		if e = core.RejectSymlinks(dst.Root(), m.StageDir, true); e != nil {
			return false, e
		}
		if !published {
			for _, rel := range m.OwnedPaths {
				top, _, _ := strings.Cut(rel, string(filepath.Separator))
				allowed := rel == identityName || top == "sessions" || top == "tool-details" || top == "session-mirrors"
				if !filepath.IsLocal(rel) || filepath.Clean(rel) != rel || !allowed {
					return false, fmt.Errorf("invalid export path %q", rel)
				}
				if e = core.RejectSymlinks(dst.Root(), rel, true); e != nil {
					return false, e
				}
			}
			if e = rollbackExportPaths(dst, m.OwnedPaths); e != nil {
				return false, e
			}
		}
		if e = os.RemoveAll(filepath.Join(dst.Root(), m.StageDir)); e != nil {
			return false, e
		}
		if e = finishExportPublish(marker, dst.Root()); e != nil {
			return false, e
		}
	}
	sweptStage := false
	for _, name := range stages {
		path := filepath.Join(dst.Root(), name)
		if _, e := os.Lstat(path); os.IsNotExist(e) {
			continue
		} else if e != nil {
			return false, e
		}
		owned, e := isOwnedExportStageDir(dst, name)
		if e != nil {
			return false, e
		}
		if !owned {
			continue
		}
		if e := os.RemoveAll(path); e != nil {
			return false, e
		}
		sweptStage = true
	}
	if sweptStage {
		if err = exportSyncDir(dst.Root()); err != nil {
			return false, err
		}
	}
	return !published && (len(markers) > 0 || sweptStage), nil
}

func rollbackExportPaths(dst core.DataLayout, owned []string) error {
	var failures []error
	for _, rel := range slices.Backward(owned) {
		if err := os.Remove(filepath.Join(dst.Root(), rel)); err != nil && !os.IsNotExist(err) {
			failures = append(failures, err)
		}
	}
	return errors.Join(failures...)
}

// A new directory becomes durable when its parent is synced. Record the
// chain before creating anything, including the first existing parent.
func exportAncestors(root string) ([]string, error) {
	var parents []string
	for dir := filepath.Dir(root); ; dir = filepath.Dir(dir) {
		parents = append(parents, dir)
		_, err := os.Stat(dir)
		if err == nil {
			return parents, nil
		}
		if !os.IsNotExist(err) || filepath.Dir(dir) == dir {
			return nil, err
		}
	}
}

func removeMarkerAndSync(marker, root string) error {
	if err := os.Remove(marker); err != nil {
		return err
	}
	return exportSyncDir(root)
}

// Make payload rollback or stage removal durable before forgetting the manifest.
func finishExportPublish(marker, root string) error {
	if err := exportSyncDir(root); err != nil {
		return err
	}
	return removeMarkerAndSync(marker, root)
}

// Install the closed database last. The durable inventory lets the next
// exporter roll back a crash before the link, or finish cleanup after it.
func publishWorkspace(stage, dst core.DataLayout, ancestorsToSync []string) (published bool, err error) {
	if err = checkExportDestination(dst); err != nil {
		return false, err
	}
	m := exportPublishManifest{StageDir: filepath.Base(stage.Root())}
	dirs := map[string]bool{}
	for _, root := range []string{stage.ToolDetailsDir(), stage.SessionsDir(), stage.SessionMirrorBuildDir("", "")} {
		if _, e := os.Lstat(root); os.IsNotExist(e) {
			continue
		}
		err = filepath.WalkDir(root, func(path string, entry os.DirEntry, e error) error {
			if e != nil {
				return e
			}
			rel, e := filepath.Rel(stage.Root(), path)
			if e != nil {
				return e
			}
			m.OwnedPaths = append(m.OwnedPaths, rel)
			if entry.IsDir() {
				dirs[rel] = true
			}
			return nil
		})
		if err != nil {
			return false, err
		}
	}
	if _, e := os.Lstat(stage.InstanceIdentity()); e == nil {
		m.OwnedPaths = append(m.OwnedPaths, filepath.Base(stage.InstanceIdentity()))
	} else if !os.IsNotExist(e) {
		return false, e
	}
	marker := filepath.Join(dst.Root(), fmt.Sprintf("%s%x.json", exportPublishPrefix, exportNonce()))
	data, err := json.Marshal(m)
	if err != nil {
		return false, err
	}
	// AtomicWrite syncs the file and its parent before any payload is installed.
	if err = core.AtomicWrite(marker, data); err != nil {
		return false, err
	}
	created := 0
	defer func() {
		if published {
			return
		}
		if e := rollbackExportPaths(dst, m.OwnedPaths[:created]); e != nil {
			err = errors.Join(err, e)
			return
		}
		err = errors.Join(err, finishExportPublish(marker, dst.Root()))
	}()
	for _, rel := range m.OwnedPaths {
		target := filepath.Join(dst.Root(), rel)
		if dirs[rel] {
			err = os.Mkdir(target, 0700)
		} else {
			err = os.Link(filepath.Join(stage.Root(), rel), target)
		}
		if err != nil {
			return false, err
		}
		created++
	}
	for _, rel := range slices.Backward(m.OwnedPaths) {
		if dirs[rel] {
			if err = exportSyncDir(filepath.Join(dst.Root(), rel)); err != nil {
				return false, err
			}
		}
	}
	if err = exportSyncDir(dst.Root()); err != nil {
		return false, err
	}
	if err = os.Link(stage.Database(), dst.Database()); err != nil {
		return false, err
	}
	if err = syncExportFile(dst.Database()); err != nil {
		return true, err
	}
	if err = exportSyncDir(dst.Root()); err != nil {
		return true, err
	}
	for _, parent := range ancestorsToSync {
		if err = exportSyncDir(parent); err != nil {
			return true, err
		}
	}
	if err = os.RemoveAll(stage.Root()); err != nil {
		return true, err
	}
	return true, finishExportPublish(marker, dst.Root())
}

const exportCleanupPrefix = ".mj-export-cleanup."

func removeExport(src core.DataLayout, p *store.WorkspaceExportPlan, i *exportCleanup, r *WorkspaceExportResult) error {
	path := filepath.Join(src.Root(), fmt.Sprintf("%s%x.json", exportCleanupPrefix, exportNonce()))
	data, err := json.Marshal(i)
	if err != nil {
		return err
	}
	if err = core.AtomicWrite(path, data); err != nil {
		return err
	}
	if err = store.PurgeExportedWorkspace(src.Database(), p); err != nil {
		return errors.Join(err, finishExportCleanup(src, path, i))
	}
	r.RemovedFromSource = true
	r.WorkspaceRemoved = p.WorkspaceID != core.DefaultWorkspaceID
	if err = finishExportCleanup(src, path, i); err != nil {
		r.CleanupWarnings = append(r.CleanupWarnings, err.Error())
	}
	return nil
}

// ReconcileExportCleanup retries committed file removals while the daemon
// owns the controller lock and before background work starts.
func ReconcileExportCleanup() error { return reconcileExportCleanup(core.CurrentDataLayout()) }

func reconcileExportCleanup(src core.DataLayout) error {
	entries, err := os.ReadDir(src.Root())
	if err != nil {
		return err
	}
	var failures []error
	for _, entry := range entries {
		name := entry.Name()
		if !strings.HasPrefix(name, exportCleanupPrefix) || !strings.HasSuffix(name, ".json") {
			continue
		}
		path := filepath.Join(src.Root(), name)
		if !entry.Type().IsRegular() {
			failures = append(failures, fmt.Errorf("invalid export cleanup file %s", path))
			continue
		}
		data, e := os.ReadFile(path)
		var i exportCleanup
		if e == nil {
			e = json.Unmarshal(data, &i)
		}
		if e == nil {
			e = finishExportCleanup(src, path, &i)
		}
		if e != nil {
			failures = append(failures, fmt.Errorf("finish %s: %w", path, e))
		}
	}
	return errors.Join(failures...)
}

// Never replay a SQL deletion. A surviving context means the purge didn't
// commit, so only the intent itself may be discarded.
func finishExportCleanup(src core.DataLayout, path string, i *exportCleanup) error {
	c, err := store.OpenConnectionReadOnly(src.Database())
	if err != nil {
		return err
	}
	defer c.Close()
	ids := map[string]bool{}
	for _, id := range i.SessionIDs {
		var live bool
		if err = c.QueryRow("SELECT EXISTS(SELECT 1 FROM session_contexts WHERE session_id=?)", id).Scan(&live); err != nil {
			return err
		}
		if live {
			return removeMarkerAndSync(path, src.Root())
		}
		ids[id] = true
	}
	for _, list := range [][]string{i.OperationalSessions, i.MirrorSessions, i.AttachmentSessions} {
		for _, id := range list {
			if !ids[id] || core.ValidateID("session", id) != nil {
				return fmt.Errorf("invalid cleanup session %q", id)
			}
		}
	}
	for _, name := range i.ToolDetails {
		id, ok := strings.CutSuffix(name, ".mjtd")
		if !ok || !ids[id] || core.ValidateID("session", id) != nil {
			return fmt.Errorf("invalid cleanup file %q", name)
		}
	}
	if len(i.ManagedArchives) > 0 {
		if err = checkExportArchives(c, i.ManagedArchives, ids); err != nil {
			return err
		}
	}
	var failures []error
	record := func(e error) {
		if e != nil {
			failures = append(failures, e)
		}
	}
	for _, id := range i.OperationalSessions {
		if e := core.RejectSymlinks(src.SessionsDir(), id, true); e != nil {
			record(e)
			continue
		}
		if _, e := os.Lstat(filepath.Dir(src.SessionAttachmentsDir(id))); os.IsNotExist(e) {
			continue
		} else if e != nil {
			record(e)
			continue
		}
		a, e := core.AttachmentStoreControllerAt(src, id)
		if e == nil {
			e = a.RemoveSessionData()
		}
		record(e)
	}
	for _, id := range i.MirrorSessions {
		if e := core.RejectSymlinks(src.SessionMirrorBuildDir("", ""), id, true); e != nil {
			record(e)
			continue
		}
		record(core.RemoveDirAllChecked(src.SessionMirrorBuildDir(id, "")))
	}
	for root, names := range map[string][]string{src.ToolDetailsDir(): i.ToolDetails, src.SessionsDir(): i.ManagedArchives} {
		for _, name := range names {
			if e := core.RejectSymlinks(root, name, true); e != nil {
				record(e)
				continue
			}
			if e := os.Remove(filepath.Join(root, name)); !os.IsNotExist(e) {
				record(e)
			}
		}
	}
	// Replays must sync even if a previous attempt already unlinked the file.
	for parent, count := range map[string]int{
		src.SessionMirrorBuildDir("", ""): len(i.MirrorSessions),
		src.ToolDetailsDir():              len(i.ToolDetails),
		src.SessionsDir():                 len(i.ManagedArchives),
	} {
		if count == 0 {
			continue
		}
		e := exportSyncDir(parent)
		if errors.Is(e, os.ErrNotExist) {
			e = exportSyncDir(src.Root())
		}
		record(e)
	}
	if len(failures) > 0 {
		return errors.Join(failures...)
	}
	return removeMarkerAndSync(path, src.Root())
}

func checkExportArchives(c *store.Connection, names []string, ids map[string]bool) error {
	refs, err := store.ReferencedCheckpointArchiveNames(c, nil)
	if err != nil {
		return err
	}
	for _, name := range names {
		if err := core.ValidateWorkerRootFileName(name); err != nil {
			return err
		}
		if parsed := store.ParseManagedCheckpointArchiveName(name); parsed != nil && !ids[parsed.SessionID] {
			return fmt.Errorf("checkpoint %s not owned by exported sessions", name)
		}
		if id, ok := refs[name]; ok {
			return fmt.Errorf("checkpoint still referenced: %s by %s", name, id)
		}
	}
	return nil
}
