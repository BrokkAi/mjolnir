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

func checkExportDestination(d core.DataLayout) error {
	db := d.Database()
	for _, path := range []string{db, d.DatabaseWAL(), d.DatabaseSHM(), db + "-journal", d.DaemonJSON(), d.APIEndpoint(), d.DaemonContainer(), d.SessionsDir(), d.ToolDetailsDir(), d.SessionMirrorBuildDir("", "")} {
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
	if err := checkExportDestination(dst); err != nil {
		return nil, err
	}
	rev, err := store.ReadSchemaStateAt(src.Database())
	if err != nil {
		return nil, err
	}
	ws, err := store.ResolveWorkspaceExportTarget(src.Database(), o.Workspace)
	if err != nil {
		return nil, err
	}
	if rev == store.StoreSchemaVersion {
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
	if err := core.CreateOwnerOnlyDirectory(filepath.Dir(dst.Root())); err != nil {
		return nil, err
	}
	createErr := os.Mkdir(dst.Root(), 0700)
	if createErr != nil && !os.IsExist(createErr) {
		return nil, createErr
	}
	var locks []*core.FileLock
	var guard any
	var stopped, destinationLocked bool
	defer func() {
		for _, lock := range slices.Backward(locks) {
			lock.Drop()
		}
		if result == nil && createErr == nil && destinationLocked {
			for _, path := range []string{dst.ControllerLock(), dst.DaemonStoreFenceLock(), dst.DaemonStartLock()} {
				if f, e := os.Lstat(path); e == nil && f.Mode().IsRegular() && f.Size() == 0 {
					_ = os.Remove(path)
				}
			}
			_ = os.Remove(dst.Root())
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
	destinationLocked = true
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
	fence, err := store.ReadStoreFenceFile(src.Database())
	if err != nil {
		return nil, err
	}
	if fence != nil {
		return nil, errors.New("source store fenced for migration")
	}
	if err = store.VerifyWritableSchemaAt(src.Database()); err != nil {
		return nil, err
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
	dir, err := os.MkdirTemp(dst.Root(), ".mj-workspace-export-stage.")
	if err != nil {
		return nil, err
	}
	defer func() {
		if e := os.RemoveAll(dir); e != nil {
			if result != nil {
				r.CleanupWarnings = append(r.CleanupWarnings, e.Error())
			} else {
				err = errors.Join(err, e)
			}
		}
	}()
	stage := core.DataLayoutAt(dir)
	intent, err := stageWorkspace(ctx, src, stage, p, r, o.Remove)
	if err != nil {
		return nil, err
	}
	if err = ctx.Err(); err != nil {
		return nil, err
	}
	published, err := publishWorkspace(stage, dst)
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
			return r, fmt.Errorf("destination published at %s, source database left unchanged: %w", dst.Root(), err)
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
	return core.SyncDirectory(filepath.Dir(dest))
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

// Publish directories and hard links exclusively. Roll back in reverse order
// so even unexpected entries added to a new directory survive a failed export.
func publishWorkspace(stage, dst core.DataLayout) (published bool, err error) {
	var owned, dirs []string
	defer func() {
		if !published {
			for _, path := range slices.Backward(owned) {
				if e := os.Remove(path); e != nil {
					err = errors.Join(err, e)
				}
			}
		}
	}()
	if err = checkExportDestination(dst); err != nil {
		return false, err
	}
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
			target := filepath.Join(dst.Root(), rel)
			if entry.IsDir() {
				e = os.Mkdir(target, 0700)
				dirs = append(dirs, target)
			} else {
				e = os.Link(path, target)
			}
			if e == nil {
				owned = append(owned, target)
			}
			return e
		})
		if err != nil {
			return false, err
		}
	}
	for _, d := range slices.Backward(dirs) {
		if err = core.SyncDirectory(d); err != nil {
			return false, err
		}
	}
	if err = core.SyncDirectory(dst.Root()); err != nil {
		return false, err
	}
	if err = os.Link(stage.Database(), dst.Database()); err != nil {
		return false, err
	}
	if err = core.SyncDirectory(dst.Root()); err != nil {
		return true, err
	}
	return true, core.SyncDirectory(filepath.Dir(dst.Root()))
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
		return errors.Join(err, os.Remove(path))
	}
	r.RemovedFromSource = true
	r.WorkspaceRemoved = p.WorkspaceID != core.DefaultWorkspaceID
	if err = finishExportCleanup(src, path, i); err != nil {
		r.CleanupWarnings = append(r.CleanupWarnings, err.Error())
	}
	return nil
}

func reconcileExportCleanup(src core.DataLayout) error {
	entries, err := os.ReadDir(src.Root())
	if err != nil {
		return err
	}
	for _, entry := range entries {
		name := entry.Name()
		if !strings.HasPrefix(name, exportCleanupPrefix) || !strings.HasSuffix(name, ".json") {
			continue
		}
		path := filepath.Join(src.Root(), name)
		if !entry.Type().IsRegular() {
			return fmt.Errorf("invalid export cleanup file %s", path)
		}
		data, e := os.ReadFile(path)
		if e != nil {
			return e
		}
		var i exportCleanup
		if e = json.Unmarshal(data, &i); e != nil {
			return fmt.Errorf("read %s: %w", path, e)
		}
		if e = finishExportCleanup(src, path, &i); e != nil {
			return fmt.Errorf("finish %s: %w", path, e)
		}
	}
	return nil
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
			return os.Remove(path)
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
	if len(failures) > 0 {
		return errors.Join(failures...)
	}
	return os.Remove(path)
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
