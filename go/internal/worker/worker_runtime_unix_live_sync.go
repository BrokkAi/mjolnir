// Port of mj-worker/src/worker_runtime/unix/live_sync.rs.
//
// One prepared live checkpoint sync: the worker's restore fields, the native
// files, the supplemental files and the Git capture, staged under the
// worker's root and served range by range to the connection that prepared
// it.

package worker

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/BrokkAi/mjolnir/go/internal/checkpoint"
	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// nextPrepare numbers the syncs this process prepares, from 1.
var nextPrepare atomic.Uint64

// liveSyncPermit is the ownership of the relay's one-sync lock: held from
// preparation until the prepared sync is released or dropped. Rust's owned
// mutex guard; a sync.Mutex may be unlocked by another goroutine.
type liveSyncPermit struct {
	mutex *sync.Mutex
	once  sync.Once
}

func newLiveSyncPermit(mutex *sync.Mutex) *liveSyncPermit {
	return &liveSyncPermit{mutex: mutex}
}

func (p *liveSyncPermit) release() {
	p.once.Do(p.mutex.Unlock)
}

// preparedSync is the sync a bulk connection owns until it releases it or
// disconnects. Its staging directory and the relay's sync lock go together.
type preparedSync struct {
	id        string
	directory string
	// Every selected path is reserved. An unchanged whole file has no
	// range source and maps to the empty string.
	paths  map[string]string
	permit *liveSyncPermit
}

// drop removes the staging directory and releases the sync lock, as Rust's
// Drop and then its fields' drops do. Calling it again does nothing more.
func (p *preparedSync) drop() {
	// The lock goes even if the removal panics, as a struct's fields drop
	// after its Drop.
	defer p.permit.release()
	if err := removeDirAll(p.directory); err != nil {
		slog.Warn("remove live sync staging", "error", err, "path", p.directory)
	}
}

// prepareLiveSync stages a sync. It owns permit: on any failure, including a
// panic or ctx ending, the staging is removed and the lock released before it
// returns, as Rust drops what the function holds. Ending ctx kills the Git
// capture in progress and stops staging with ctx's error.
func prepareLiveSync(ctx context.Context, root string, known []core.KnownFile, repositories []core.SyncRepository, reportDirectories *[]string, fields core.SyncWorkerFields, nativeID *string, permit *liveSyncPermit) (*preparedSync, core.RelayResponsePayload, error) {
	id := fmt.Sprintf("%d-%d", os.Getpid(), nextPrepare.Add(1))
	directory := filepath.Join(root, "sync-staging", id)
	if err := os.MkdirAll(directory, 0o777); err != nil {
		permit.release()
		return nil, nil, err
	}
	prepared := &preparedSync{id: id, directory: directory, paths: map[string]string{}, permit: permit}
	succeeded := false
	defer func() {
		if !succeeded {
			prepared.drop()
		}
	}()
	payload, err := prepared.stage(ctx, root, known, repositories, reportDirectories, fields, nativeID)
	if err != nil {
		return nil, nil, err
	}
	succeeded = true
	return prepared, payload, nil
}

// stage fills the staging directory and describes it.
func (prepared *preparedSync) stage(ctx context.Context, root string, known []core.KnownFile, repositories []core.SyncRepository, reportDirectories *[]string, fields core.SyncWorkerFields, nativeID *string) (core.RelayResponsePayload, error) {
	launch, err := core.WorkerLaunchConfigRead(filepath.Join(root, runtimeReloadLayout().settings))
	if err != nil {
		return nil, err
	}
	currentDirectory, err := os.Getwd()
	if err != nil {
		return nil, err
	}
	initializeLaunchEnvironment(&launch, currentDirectory)
	endpoint, err := credentialEndpoint(&launch)
	if err != nil {
		return nil, err
	}
	launch.HarnessHome = endpoint.Home
	builder := newSyncBuilder(ctx, prepared, known)
	ordinal := fields.Ordinal
	encodedFields, err := core.SerdeJSON(fields)
	if err != nil {
		return nil, err
	}
	if err := builder.addBytes("fields.json", encodedFields); err != nil {
		return nil, err
	}
	derived := filepath.Join(prepared.directory, "derived")
	if err := os.MkdirAll(derived, 0o777); err != nil {
		return nil, err
	}
	if nativeID != nil {
		selected, err := checkpoint.CollectNativeSyncArtifacts(ctx, launch.Harness, launch.HarnessHome, *nativeID, true, derived)
		if err != nil {
			return nil, err
		}
		for _, item := range selected {
			if err := builder.addArtifact(item.Artifact, item.SyncType, item.Derived); err != nil {
				return nil, err
			}
		}
		if launch.Harness == core.HarnessKindCodex {
			goal, found, err := codexGoalCollect(launch.HarnessHome, *nativeID)
			if err != nil {
				return nil, err
			}
			if found {
				if err := builder.addArtifact(goal, core.SyncTypeWholeFile, true); err != nil {
					return nil, err
				}
			}
		}
	}
	addSupplemental := func(artifact core.NativeArtifact) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		text, err := core.ArchivePathText(artifact.RelativePath)
		if err != nil {
			return err
		}
		if _, present := prepared.paths[core.LiveSyncNativePrefix+text]; present {
			return nil
		}
		return builder.addArtifact(artifact, core.SyncTypeWholeFile, true)
	}
	attachments := core.AttachmentStoreWorker(root)
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := attachments.VisitArchiveArtifacts(addSupplemental); err != nil {
		return nil, err
	}
	supplemental, _, err := checkpoint.CollectCheckpointReportsAndMemoryContext(ctx, root, launch.HarnessHome, launch.Cwd, reportDirectories)
	if err != nil {
		return nil, err
	}
	for _, artifact := range supplemental {
		if err := addSupplemental(artifact); err != nil {
			return nil, err
		}
	}
	// Every Git command of the capture ends when ctx does.
	runnerForSync := sync.OnceValues(func() (checkpoint.SystemGit, error) {
		return liveSyncGitRunner(ctx, root, prepared.directory, &launch)
	})
	git := []core.RepositoryGitCapture{}
	for _, repository := range repositories {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		id := repository.ID
		if id != "" && !singleNormalComponent(id) {
			return nil, errors.New("invalid repository id")
		}
		prefix := "git"
		if id != "" {
			prefix = "git/" + id
		}
		var capture core.GitCapture
		if repository.Borrowed {
			capture = core.GitCaptureBorrowed{}
		} else {
			base := filepath.Join(prepared.directory, fmt.Sprintf("capture-%d", len(git)))
			captureRoot := repository.Checkout
			if repository.Primary && core.PathStartsWith(launch.Cwd, repository.Checkout) {
				captureRoot = launch.Cwd
			}
			pack := base + ".pack"
			// Git is captured from the checkout's root, not from a
			// directory inside it.
			var snapshot checkpoint.WorkspaceSnapshot
			captured := false
			gitRunner, captureErr := runnerForSync()
			var checkout string
			var subdirectory *string
			if captureErr == nil {
				checkout, subdirectory, captureErr = checkpoint.CheckoutLocation(gitRunner, captureRoot)
			}
			if captureErr == nil {
				var originOverride *string
				required := false
				retain := false
				switch repository.AcceptedOrigin.Kind {
				case core.AcceptedOriginKindNotAccepted:
					if repository.Cutoff == nil && repository.OriginOverride == nil {
						hasOrigin, err := checkpoint.LiveCheckoutHasOrigin(gitRunner, checkout)
						if err != nil {
							captureErr = err
						} else if !hasOrigin {
							retain = true
						}
					}
					originOverride = repository.OriginOverride
				case core.AcceptedOriginKindURL:
					url := repository.AcceptedOrigin.URL
					originOverride, required = &url, true
				case core.AcceptedOriginKindNoOrigin:
					if repository.Cutoff == nil {
						retain = true
					}
				case core.AcceptedOriginKindPresentURLUnknown:
					hasOrigin, err := checkpoint.LiveCheckoutHasOrigin(gitRunner, checkout)
					switch {
					case err != nil:
						captureErr = err
					case !hasOrigin:
						captureErr = errors.New("the origin observed at acceptance is no longer configured")
					}
					required = true
				}
				if captureErr == nil && !retain {
					snapshot, captureErr = checkpoint.CaptureLiveWorkspaceSnapshotWithCutoff(gitRunner, checkout, pack,
						originOverride, &launch.SessionID, repository.Cutoff, required, repository.Managed)
					captured = captureErr == nil
				} else if captureErr == nil {
					// A local-only checkout survives Restart in place; no Git
					// part may be sent as if it could reconstruct that
					// checkout elsewhere.
					capture = core.GitCaptureRetained{Checkout: checkout}
				}
			}
			// A capture that was stopped did not fail: the whole sync is
			// abandoned rather than reported with this repository failed.
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			if captureErr != nil {
				capture = core.GitCaptureFailed{Error: captureErr.Error()}
			} else if captured {
				encoded, err := core.SerdeJSON(snapshot.Metadata)
				if err != nil {
					return nil, err
				}
				if err := builder.addBytes(prefix+"/metadata.json", encoded); err != nil {
					return nil, err
				}
				checkoutJSON, err := core.SerdeJSON(struct {
					CheckoutSubdirectory *string `json:"checkout_subdirectory"`
				}{subdirectory})
				if err != nil {
					return nil, err
				}
				if err := builder.addBytes(prefix+"/checkout.json", checkoutJSON); err != nil {
					return nil, err
				}
				if snapshot.Pack != nil {
					path := prefix + "/pack"
					if err := builder.add(checkpoint.PrepareStagedWhole(ctx, path, *snapshot.Pack, builder.known[path])); err != nil {
						return nil, err
					}
				}
				capture = core.GitCaptureCaptured{}
			}
		}
		git = append(git, core.RepositoryGitCapture{ID: id, Capture: capture})
		if err := core.LiveSyncProgress(ctx); err != nil {
			return nil, err
		}
	}
	if err := core.ReachTestHook("live_sync_worker_prepared"); err != nil {
		return nil, err
	}
	return core.RelayResponsePayloadSyncPrepared{
		PrepareID:           prepared.id,
		Files:               builder.files,
		WorkerFieldsOrdinal: ordinal,
		Git:                 git,
	}, nil
}

// Only preparation needs the previous inventory. The connection keeps
// just the paths needed to serve ranges once preparation finishes.
type syncBuilder struct {
	ctx context.Context
	*preparedSync
	known map[string]*core.KnownFile
	files []core.SyncFile
}

func newSyncBuilder(ctx context.Context, prepared *preparedSync, known []core.KnownFile) *syncBuilder {
	byPath := make(map[string]*core.KnownFile, len(known))
	for i := range known {
		if _, present := byPath[known[i].Path]; !present {
			byPath[known[i].Path] = &known[i]
		}
	}
	return &syncBuilder{ctx: ctx, preparedSync: prepared, known: byPath}
}

func (b *syncBuilder) nextPath() string {
	return filepath.Join(b.directory, fmt.Sprintf("file-%d", len(b.files)))
}

func (b *syncBuilder) addBytes(path string, data []byte) error {
	return b.add(checkpoint.PrepareWholeBytes(b.ctx, path, data, b.nextPath(), b.known[path]))
}

func (b *syncBuilder) addArtifact(artifact core.NativeArtifact, syncType core.SyncType, derived bool) error {
	text, err := core.ArchivePathText(artifact.RelativePath)
	if err != nil {
		return err
	}
	path := core.LiveSyncNativePrefix + text
	switch data := artifact.Data.(type) {
	case core.NativeArtifactDataBytes:
		if syncType != core.SyncTypeWholeFile {
			return fmt.Errorf("unexpected in-memory sync type %q for %s", syncType, path)
		}
		return b.addBytes(path, data)
	case core.NativeArtifactDataFile:
		if syncType == core.SyncTypeSqlitePages && !derived {
			// Untransformed databases are read in one transaction.
			return b.add(checkpoint.PrepareSqliteDirect(b.ctx, path, string(data), b.nextPath(), b.known[path]))
		}
		return b.add(checkpoint.PrepareFile(b.ctx, path, string(data), b.nextPath(), syncType, b.known[path]))
	default:
		return errors.New("native artifact has no data")
	}
}

func (b *syncBuilder) add(file checkpoint.PreparedFile, err error) error {
	if err != nil {
		return err
	}
	path := file.File.Path
	if _, present := b.paths[path]; present {
		return fmt.Errorf("duplicate live sync path %s", path)
	}
	b.paths[path] = file.ReadPath
	b.files = append(b.files, file.File)
	return core.LiveSyncProgress(b.ctx)
}

// singleNormalComponent is whether id, as a Rust path, is exactly one normal
// component: not empty, not rooted, not "." or "..", and not several
// components. Rust's Path::components drops empty and interior "." parts.
func singleNormalComponent(id string) bool {
	if strings.HasPrefix(id, "/") {
		return false
	}
	components := []string{}
	for index, part := range strings.Split(id, "/") {
		switch {
		case part == "":
		case part == "." && index != 0:
		default:
			components = append(components, part)
		}
	}
	return len(components) == 1 && components[0] != "." && components[0] != ".."
}

// readLiveSync serves len bytes at offset of one prepared file, base64
// encoded.
func readLiveSync(ctx context.Context, prepared *preparedSync, id string, file string, offset uint64, length uint64) (core.RelayResponsePayload, error) {
	if prepared.id != id {
		return nil, errors.New("unknown prepare id")
	}
	if length > core.RelayReplayByteBudget {
		return nil, errors.New("range exceeds relay frame budget")
	}
	path, ok := prepared.paths[file]
	if !ok || path == "" {
		return nil, errors.New("unknown sync file")
	}
	input, err := core.NativeArtifactDataOpenFile(path)
	if err != nil {
		return nil, err
	}
	defer input.Close() //nolint:errcheck // read-only handle
	end := offset + length
	if end < offset {
		return nil, errors.New("range overflow")
	}
	info, err := input.Stat()
	if err != nil {
		return nil, err
	}
	if end > uint64(info.Size()) {
		return nil, errors.New("range exceeds file")
	}
	if _, err := input.Seek(int64(offset), io.SeekStart); err != nil {
		return nil, err
	}
	data := make([]byte, length)
	if err := readFully(core.LiveSyncReader(ctx, input), data); err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return core.RelayResponsePayloadSyncRange{Data: base64.StdEncoding.EncodeToString(data)}, nil
}

// readFully is std::io::Read::read_exact.
func readFully(input io.Reader, buffer []byte) error {
	if _, err := io.ReadFull(input, buffer); err != nil {
		if errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, io.EOF) {
			return errors.New("failed to fill whole buffer")
		}
		return err
	}
	return nil
}

// releaseLiveSync removes the prepared sync's staging. The caller drops the
// sync itself.
func releaseLiveSync(ctx context.Context, prepared *preparedSync, id string) (core.RelayResponsePayload, error) {
	if prepared.id != id {
		return nil, errors.New("unknown prepare id")
	}
	if err := removeStagingProgress(ctx, prepared.directory); err != nil {
		return nil, fmt.Errorf("remove live sync staging: %w", err)
	}
	return core.RelayResponsePayloadSyncReleased{}, nil
}

// removeStagingProgress is removeDirAllStrict for a staging directory, one
// top-level entry at a time through the no-follow remover. It reports each
// completed entry and stops between entries when ctx ends; the connection's
// deferred drop then finishes the removal.
func removeStagingProgress(ctx context.Context, path string) error {
	info, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if !info.IsDir() {
		return removeDirAllStrict(path)
	}
	if err := removeStagingEntries(ctx, path); err != nil {
		return err
	}
	return core.RemoveDirAllChecked(path)
}

// Windows requires the directory handle to close before removing the root.
func removeStagingEntries(ctx context.Context, path string) error {
	directory, err := core.OpenDirNoFollow(path)
	if err != nil {
		return err
	}
	defer directory.Close() //nolint:errcheck // read-only handle
	names, err := directory.Readdirnames(-1)
	if err != nil {
		return err
	}
	for _, name := range names {
		if err := ctx.Err(); err != nil {
			return err
		}
		outcome, err := core.RemoveEntryIn(directory, name)
		if err != nil {
			return err
		}
		if outcome.IsLeftovers() {
			return fmt.Errorf("%s still has entries after removal", outcome.LeftoversPath)
		}
		if err := core.LiveSyncProgress(ctx); err != nil {
			return err
		}
	}
	return nil
}

// Use the same target settings and published Git setup as branch export.
func liveSyncGitRunner(ctx context.Context, root, stagingDir string, launch *core.WorkerLaunchConfig) (checkpoint.SystemGit, error) {
	env := core.LayerEnvironmentForTarget(os.Environ(), core.ThisMachineOS(), launch.TargetEnvironment)
	RemovePrivateLaunchSettings(env)
	attachEnv := env
	if launch.NoGithubCredentials {
		// Staging must not inherit an older generation's PATH or Git config.
		attachEnv = maps.Clone(env)
	}
	setup, err := AttachSessionGitEnvironment(root, attachEnv, launch.NoGithubCredentials)
	if err == nil && (!launch.NoGithubCredentials || setupHasCredentialFreeLaunchers(setup)) {
		return checkpoint.SystemGit{Context: ctx, Env: attachEnv}, nil
	}
	absent := errors.Is(err, os.ErrNotExist) && gitSetupAbsent(root)
	if !launch.NoGithubCredentials {
		if !absent {
			return checkpoint.SystemGit{}, err
		}
		slog.DebugContext(ctx, "could not attach session Git environment for live sync; continuing with worker environment", "error", err)
		return checkpoint.SystemGit{Context: ctx}, nil
	}
	if err == nil {
		slog.DebugContext(ctx, "published Git setup lacks credential-free launchers; staging credential-free Git setup")
	} else {
		level := slog.LevelWarn
		if absent {
			level = slog.LevelDebug
		}
		slog.Log(ctx, level, "could not attach session Git environment for live sync; staging credential-free Git setup", "error", err)
	}
	setupDir := filepath.Join(stagingDir, "git-setup")
	if err = core.CreateOwnerOnlyDirectory(setupDir); err == nil {
		err = configureGitSetupWithInstaller(ctx, setupDir, filepath.Join(root, "github-token"), maps.Clone(env), nil, nil, true, installLaunchers)
	}
	if err == nil {
		_, err = AttachSessionGitEnvironment(setupDir, env, true)
	}
	if err != nil {
		return checkpoint.SystemGit{}, fmt.Errorf("prepare credential-free live sync Git environment: %w", err)
	}
	return checkpoint.SystemGit{Context: ctx, Env: env}, nil
}
